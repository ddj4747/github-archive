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
	if c.Users[1].Login != "alice" || !c.Users[1].DiscoverRepositories || !c.Users[1].AuthenticatedEvents {
		t.Fatalf("unexpected primary user: %+v", c.Users[1])
	}
	for _, friend := range c.Users[2:] {
		if !friend.DiscoverRepositories || friend.AuthenticatedEvents || friend.PollInterval.String() != "15m0s" {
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
