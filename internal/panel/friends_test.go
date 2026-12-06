package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"githubarchive/internal/config"
	"githubarchive/internal/github"
)

func newTestPanelForFriends(t *testing.T, initialYAML string) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "config.yaml")
	cfg := "token_env: FRIENDS_TEST_TOKEN\ndata_root: '" + filepath.ToSlash(filepath.Join(root, "data")) + "'\n" + initialYAML
	if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p, path
}

func TestAddUserAutoAddsUnpopularFriendsAndInheritsSettings(t *testing.T) {
	p, path := newTestPanelForFriends(t, "users:\n  - login: existing\n")

	oldProfile, oldFriends := fetchGitHubUserProfile, fetchGitHubUserFriends
	t.Cleanup(func() {
		fetchGitHubUserProfile = oldProfile
		fetchGitHubUserFriends = oldFriends
	})

	profiles := map[string]github.UserProfile{
		"alice":   {Login: "alice", Type: "User", Followers: 10, Following: 5},
		"bob":     {Login: "bob", Type: "User", Followers: 40, Following: 59},     // 99 -> unpopular
		"popular": {Login: "popular", Type: "User", Followers: 60, Following: 40}, // 100 -> popular
		"carol":   {Login: "Carol", Type: "User", Followers: 2, Following: 3},
		"orguser": {Login: "orguser", Type: "Organization", Followers: 1, Following: 0},
	}
	var lookedUp []string
	fetchGitHubUserProfile = func(_ context.Context, _ *github.Client, login string) (github.UserProfile, error) {
		lookedUp = append(lookedUp, login)
		if prof, ok := profiles[strings.ToLower(login)]; ok {
			return prof, nil
		}
		return github.UserProfile{}, &github.HTTPStatusError{StatusCode: http.StatusNotFound}
	}
	fetchGitHubUserFriends = func(_ context.Context, _ *github.Client, login string, includeFollowers, includeFollowing bool) ([]string, error) {
		if login != "alice" || !includeFollowers || !includeFollowing {
			t.Fatalf("unexpected friends query: %s %v %v", login, includeFollowers, includeFollowing)
		}
		return []string{"EXISTING", "bob", "popular", "carol", "orguser"}, nil
	}

	body := `{"login":"alice","poll_interval":"15m","discover_repositories":true,"authenticated_events":true,"auto_add_friends":true}`
	w := request(t, p, http.MethodPost, "/api/targets/users", "localhost:8765", "http://localhost:8765", body)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	var resp addUserResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Login != "alice" || !reflect.DeepEqual(resp.AddedFriends, []string{"bob", "Carol"}) {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.AlreadyTracked != 1 || resp.SkippedFriends != 2 || resp.CheckedFriends != 4 {
		t.Fatalf("unexpected counts: %+v", resp)
	}
	for _, u := range lookedUp {
		if strings.EqualFold(u, "existing") {
			t.Fatalf("should not look up already-tracked user: %v", lookedUp)
		}
	}

	c, err := config.LoadForEditing(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Users) != 4 {
		t.Fatalf("expected 4 users, got %+v", c.Users)
	}
	// Verify alice and inherited settings on bob and Carol.
	if c.Users[1].Login != "alice" || !c.Users[1].DiscoverRepositories || !c.Users[1].AuthenticatedEvents || c.Users[1].AutoAdded {
		t.Fatalf("unexpected primary user: %+v", c.Users[1])
	}
	for _, friend := range c.Users[2:] {
		if !friend.DiscoverRepositories || friend.AuthenticatedEvents || !friend.AutoAdded || friend.PollInterval.String() != "15m0s" {
			t.Fatalf("unexpected inherited settings on friend: %+v", friend)
		}
	}
}

func TestAddUserSkipsPopularUser(t *testing.T) {
	p, path := newTestPanelForFriends(t, "users:\n  - login: existing\n")

	oldProfile, oldFriends := fetchGitHubUserProfile, fetchGitHubUserFriends
	t.Cleanup(func() {
		fetchGitHubUserProfile = oldProfile
		fetchGitHubUserFriends = oldFriends
	})

	fetchGitHubUserProfile = func(_ context.Context, _ *github.Client, login string) (github.UserProfile, error) {
		return github.UserProfile{Login: login, Type: "User", Followers: 80, Following: 20}, nil
	}
	fetchGitHubUserFriends = func(_ context.Context, _ *github.Client, _ string, _, _ bool) ([]string, error) {
		t.Fatal("should not fetch friends for popular user")
		return nil, nil
	}

	body := `{"login":"famous","auto_add_friends":true}`
	w := request(t, p, http.MethodPost, "/api/targets/users", "localhost:8765", "http://localhost:8765", body)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	var resp addUserResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.SkippedPopular || len(resp.AddedFriends) != 0 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	c, err := config.LoadForEditing(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Users) != 2 || c.Users[1].Login != "famous" {
		t.Fatalf("primary user not saved: %+v", c.Users)
	}
}

func TestAddUserRateLimitStillSavesPrimaryAndPartialFriends(t *testing.T) {
	p, path := newTestPanelForFriends(t, "users:\n  - login: existing\n")

	oldProfile, oldFriends := fetchGitHubUserProfile, fetchGitHubUserFriends
	t.Cleanup(func() {
		fetchGitHubUserProfile = oldProfile
		fetchGitHubUserFriends = oldFriends
	})

	fetchGitHubUserProfile = func(_ context.Context, _ *github.Client, login string) (github.UserProfile, error) {
		switch login {
		case "alice":
			return github.UserProfile{Login: "alice", Type: "User", Followers: 2, Following: 0}, nil
		case "bob":
			return github.UserProfile{Login: "bob", Type: "User", Followers: 5, Following: 5}, nil
		default:
			return github.UserProfile{}, &github.HTTPStatusError{StatusCode: http.StatusTooManyRequests}
		}
	}
	fetchGitHubUserFriends = func(_ context.Context, _ *github.Client, _ string, _, _ bool) ([]string, error) {
		return []string{"bob", "carol"}, nil
	}

	body := `{"login":"alice","auto_add_friends":true}`
	w := request(t, p, http.MethodPost, "/api/targets/users", "localhost:8765", "http://localhost:8765", body)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	var resp addUserResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.RateLimited || !reflect.DeepEqual(resp.AddedFriends, []string{"bob"}) {
		t.Fatalf("unexpected response: %+v", resp)
	}
	c, err := config.LoadForEditing(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Users) != 3 {
		t.Fatalf("expected 3 users, got %+v", c.Users)
	}
}

func TestAddUserValidationAndOptOut(t *testing.T) {
	p, _ := newTestPanelForFriends(t, "users:\n  - login: existing\n")

	oldProfile, oldFriends := fetchGitHubUserProfile, fetchGitHubUserFriends
	t.Cleanup(func() {
		fetchGitHubUserProfile = oldProfile
		fetchGitHubUserFriends = oldFriends
	})
	fetchGitHubUserProfile = func(_ context.Context, _ *github.Client, _ string) (github.UserProfile, error) {
		t.Fatal("GitHub API should not be called")
		return github.UserProfile{}, nil
	}
	fetchGitHubUserFriends = func(_ context.Context, _ *github.Client, _ string, _, _ bool) ([]string, error) {
		t.Fatal("GitHub API should not be called")
		return nil, nil
	}

	// Duplicate user
	w := request(t, p, http.MethodPost, "/api/targets/users", "localhost:8765", "http://localhost:8765", `{"login":"EXISTING","auto_add_friends":true}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("duplicate user: got %d", w.Code)
	}
	// Invalid login
	w = request(t, p, http.MethodPost, "/api/targets/users", "localhost:8765", "http://localhost:8765", `{"login":"../bad","auto_add_friends":true}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid login: got %d", w.Code)
	}
	// Invalid poll interval
	w = request(t, p, http.MethodPost, "/api/targets/users", "localhost:8765", "http://localhost:8765", `{"login":"alice","poll_interval":"nope","auto_add_friends":true}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid poll interval: got %d", w.Code)
	}
	// Opt-out works without calling GitHub
	w = request(t, p, http.MethodPost, "/api/targets/users", "localhost:8765", "http://localhost:8765", `{"login":"alice","auto_add_friends":false}`)
	if w.Code != http.StatusOK {
		t.Fatalf("opt-out: got %d %s", w.Code, w.Body.String())
	}
}

func TestCheckFriendsSingleAndAllExistingUsers(t *testing.T) {
	p, path := newTestPanelForFriends(t, "users:\n  - login: alice\n    discover_repositories: true\n    poll_interval: 10m\n  - login: dave\n")

	oldProfile, oldFriends := fetchGitHubUserProfile, fetchGitHubUserFriends
	t.Cleanup(func() {
		fetchGitHubUserProfile = oldProfile
		fetchGitHubUserFriends = oldFriends
	})

	profiles := map[string]github.UserProfile{
		"alice": {Login: "alice", Type: "User", Followers: 3, Following: 2},
		"dave":  {Login: "dave", Type: "User", Followers: 5, Following: 1},
		"bob":   {Login: "bob", Type: "User", Followers: 10, Following: 10},
		"erin":  {Login: "erin", Type: "User", Followers: 4, Following: 4},
	}
	fetchGitHubUserProfile = func(_ context.Context, _ *github.Client, login string) (github.UserProfile, error) {
		if prof, ok := profiles[strings.ToLower(login)]; ok {
			return prof, nil
		}
		return github.UserProfile{}, &github.HTTPStatusError{StatusCode: http.StatusNotFound}
	}
	fetchGitHubUserFriends = func(_ context.Context, _ *github.Client, login string, _, _ bool) ([]string, error) {
		switch strings.ToLower(login) {
		case "alice":
			return []string{"bob"}, nil
		case "dave":
			return []string{"erin"}, nil
		default:
			return []string{}, nil
		}
	}

	// Validation errors
	if w := request(t, p, http.MethodPost, "/api/targets/users/friends", "localhost:8765", "http://localhost:8765", `{"login":"missing"}`); w.Code != http.StatusNotFound {
		t.Fatalf("missing user: got %d", w.Code)
	}
	if w := request(t, p, http.MethodPost, "/api/targets/users/friends", "localhost:8765", "http://localhost:8765", `{"login":"alice","all":true}`); w.Code != http.StatusBadRequest {
		t.Fatalf("both login and all: got %d", w.Code)
	}

	// Single existing user check
	w := request(t, p, http.MethodPost, "/api/targets/users/friends", "localhost:8765", "http://localhost:8765", `{"login":"alice"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("single check: %d %s", w.Code, w.Body.String())
	}
	var resp checkFriendsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.CheckedUsers != 1 || !reflect.DeepEqual(resp.AddedFriends, []string{"bob"}) {
		t.Fatalf("single check resp: %+v", resp)
	}

	// Single check on auto-added user bob is rejected
	if w := request(t, p, http.MethodPost, "/api/targets/users/friends", "localhost:8765", "http://localhost:8765", `{"login":"bob"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("auto-added user check: got %d", w.Code)
	}

	// Check all existing users (skips auto-added bob, checks only alice and dave -> adds erin from dave)
	w = request(t, p, http.MethodPost, "/api/targets/users/friends", "localhost:8765", "http://localhost:8765", `{"all":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("all check: %d %s", w.Code, w.Body.String())
	}
	resp = checkFriendsResponse{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.CheckedUsers != 2 || !reflect.DeepEqual(resp.AddedFriends, []string{"erin"}) {
		t.Fatalf("all check resp: %+v", resp)
	}

	c, err := config.LoadForEditing(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Users) != 4 {
		t.Fatalf("expected 4 users, got %+v", c.Users)
	}
	// bob inherited alice's discover_repositories and poll_interval; erin inherited dave's defaults
	if c.Users[2].Login != "bob" || !c.Users[2].DiscoverRepositories || !c.Users[2].AutoAdded || c.Users[2].PollInterval.String() != "10m0s" {
		t.Fatalf("unexpected bob config: %+v", c.Users[2])
	}
	if c.Users[3].Login != "erin" || c.Users[3].DiscoverRepositories || !c.Users[3].AutoAdded {
		t.Fatalf("unexpected erin config: %+v", c.Users[3])
	}
}

func TestDailyScheduledFriendCheckRespects24HourPeriod(t *testing.T) {
	p, path := newTestPanelForFriends(t, "users:\n  - login: alice\n")

	oldProfile, oldFriends, oldNow := fetchGitHubUserProfile, fetchGitHubUserFriends, friendNow
	t.Cleanup(func() {
		fetchGitHubUserProfile = oldProfile
		fetchGitHubUserFriends = oldFriends
		friendNow = oldNow
	})

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	friendNow = func() time.Time { return now }

	calls := 0
	var aliceFriends []string
	fetchGitHubUserProfile = func(_ context.Context, _ *github.Client, login string) (github.UserProfile, error) {
		calls++
		return github.UserProfile{Login: login, Type: "User", Followers: 2, Following: 1}, nil
	}
	fetchGitHubUserFriends = func(_ context.Context, _ *github.Client, login string, _, _ bool) ([]string, error) {
		if strings.EqualFold(login, "alice") {
			return aliceFriends, nil
		}
		if strings.EqualFold(login, "bob") {
			t.Fatal("auto-added user bob should never be scanned as a starter")
		}
		return []string{}, nil
	}

	// First run: existing user alice has never been checked -> checked and bob is added.
	aliceFriends = []string{"bob"}
	p.runScheduledFriendCheck(context.Background())
	if calls != 2 {
		t.Fatalf("expected 2 profile lookups (alice + bob), got %d", calls)
	}
	c, err := config.LoadForEditing(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Users) != 2 || c.Users[1].Login != "bob" {
		t.Fatalf("expected bob added, got %+v", c.Users)
	}

	// Second run 1 hour later: both alice and bob were checked < 24h ago -> zero API calls.
	now = now.Add(time.Hour)
	calls = 0
	aliceFriends = []string{"bob", "carol"}
	p.runScheduledFriendCheck(context.Background())
	if calls != 0 {
		t.Fatalf("expected 0 calls within 24h, got %d", calls)
	}

	// Third run 25 hours after first check: due again -> carol is discovered and added.
	now = now.Add(24 * time.Hour)
	p.runScheduledFriendCheck(context.Background())
	c, err = config.LoadForEditing(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Users) != 3 || c.Users[2].Login != "carol" {
		t.Fatalf("expected carol added after 24h, got %+v", c.Users)
	}
}

func TestFriendSettingsAndDepthLimit(t *testing.T) {
	p, path := newTestPanelForFriends(t, "users:\n  - login: existing\n")

	oldProfile, oldFriends := fetchGitHubUserProfile, fetchGitHubUserFriends
	t.Cleanup(func() {
		fetchGitHubUserProfile = oldProfile
		fetchGitHubUserFriends = oldFriends
	})

	// Default settings
	w := request(t, p, http.MethodGet, "/api/targets/users/friend-settings", "localhost:8765", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("get settings: %d %s", w.Code, w.Body.String())
	}
	var got friendScanSettings
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got != defaultFriendScanSettings() {
		t.Fatalf("defaults: %+v", got)
	}

	// Invalid settings rejected
	if w := request(t, p, http.MethodPut, "/api/targets/users/friend-settings", "localhost:8765", "http://localhost:8765", `{"max_connections":100,"max_depth":5,"max_checks":40}`); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid depth accepted: %d", w.Code)
	}

	// Set max_connections=50, max_depth=2, max_checks=20
	w = request(t, p, http.MethodPut, "/api/targets/users/friend-settings", "localhost:8765", "http://localhost:8765", `{"max_connections":50,"max_depth":2,"max_checks":20}`)
	if w.Code != http.StatusOK {
		t.Fatalf("put settings: %d %s", w.Code, w.Body.String())
	}

	// Graph: alice (depth 0) -> bob (depth 1) -> carol (depth 2) -> dave (should NOT be reached at depth 2)
	// Also alice -> medium (60 connections >= 50 -> skipped!)
	profiles := map[string]github.UserProfile{
		"alice":  {Login: "alice", Type: "User", Followers: 5, Following: 5},
		"bob":    {Login: "bob", Type: "User", Followers: 5, Following: 5},
		"carol":  {Login: "carol", Type: "User", Followers: 5, Following: 5},
		"dave":   {Login: "dave", Type: "User", Followers: 5, Following: 5},
		"medium": {Login: "medium", Type: "User", Followers: 30, Following: 30},
	}
	fetchGitHubUserProfile = func(_ context.Context, _ *github.Client, login string) (github.UserProfile, error) {
		return profiles[strings.ToLower(login)], nil
	}
	fetchGitHubUserFriends = func(_ context.Context, _ *github.Client, login string, _, _ bool) ([]string, error) {
		switch strings.ToLower(login) {
		case "alice":
			return []string{"bob", "medium"}, nil
		case "bob":
			return []string{"carol"}, nil
		case "carol":
			t.Fatal("depth-2 user carol should not be scanned when max_depth=2")
			return nil, nil
		default:
			return []string{}, nil
		}
	}

	w = request(t, p, http.MethodPost, "/api/targets/users", "localhost:8765", "http://localhost:8765", `{"login":"alice","auto_add_friends":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("add alice: %d %s", w.Code, w.Body.String())
	}
	var resp addUserResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resp.AddedFriends, []string{"bob", "carol"}) {
		t.Fatalf("unexpected added friends: %+v", resp)
	}

	c, err := config.LoadForEditing(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Users) != 4 {
		t.Fatalf("expected 4 users, got %+v", c.Users)
	}
	if c.Users[2].Login != "bob" || c.Users[2].AutoAddedDepth != 1 || c.Users[3].Login != "carol" || c.Users[3].AutoAddedDepth != 2 {
		t.Fatalf("unexpected depths: %+v", c.Users)
	}

	// Depth-2 user carol is rejected as starter when max_depth=2
	if w := request(t, p, http.MethodPost, "/api/targets/users/friends", "localhost:8765", "http://localhost:8765", `{"login":"carol"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("depth-2 user should be rejected: %d", w.Code)
	}
}
