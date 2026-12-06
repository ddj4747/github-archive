package github

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func testWebServer(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	oldBase, oldDelay := webBase, webRequestDelay
	webBase = srv.URL
	webRequestDelay = 0
	t.Cleanup(func() {
		webBase = oldBase
		webRequestDelay = oldDelay
	})
	c, err := NewPublic()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestGetUserProfileHTML(t *testing.T) {
	c := testWebServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/alice" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("public HTML fetch should not send credentials")
		}
		fmt.Fprint(w, `<html><body>
			<a href="/alice?tab=followers"><span>12</span> followers</a>
			<a href="/alice?tab=following"><span>1.5k</span> following</a>
		</body></html>`)
	})
	profile, err := GetUserProfile(context.Background(), c, " alice ")
	if err != nil {
		t.Fatal(err)
	}
	if profile.Login != "alice" || profile.Followers != 12 || profile.Following != 1500 {
		t.Fatalf("unexpected profile: %+v", profile)
	}
	if _, err := GetUserProfile(context.Background(), c, "../bad"); err == nil {
		t.Fatal("invalid login accepted")
	}
}

func TestGetUserProfileHTMLRejectsSignInAndMissingCounts(t *testing.T) {
	c := testWebServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/signin" {
			fmt.Fprint(w, `<html><title>Sign in to GitHub</title></html>`)
			return
		}
		fmt.Fprint(w, `<html><body><div>Organization page with no follow tabs</div></body></html>`)
	})
	if _, err := GetUserProfile(context.Background(), c, "signin"); err == nil {
		t.Fatal("sign-in page should fail")
	}
	if _, err := GetUserProfile(context.Background(), c, "orgonly"); err == nil {
		t.Fatal("missing counts should fail")
	}
}

func TestGetUserProfileHTMLRateLimitReturnsWithoutRetry(t *testing.T) {
	calls := 0
	c := testWebServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	start := time.Now()
	_, err := GetUserProfile(context.Background(), c, "alice")
	status, ok := err.(*HTTPStatusError)
	if !ok || status.StatusCode != http.StatusTooManyRequests || calls != 1 || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestListUserFriendsHTMLPaginatesAndDeduplicates(t *testing.T) {
	var requests []string
	c := testWebServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path+"?"+r.URL.RawQuery)
		tab := r.URL.Query().Get("tab")
		page := r.URL.Query().Get("page")
		switch {
		case tab == "followers" && page == "":
			fmt.Fprint(w, `<html><body>
				<a data-hovercard-type="user" href="/Bob">Bob</a>
				<a data-hovercard-type="user" href="/alice">alice</a>
				<a data-hovercard-type="organization" href="/myorg">myorg</a>
				<a rel="next" href="/alice?page=2&amp;tab=followers">Next</a>
			</body></html>`)
		case tab == "followers" && page == "2":
			fmt.Fprint(w, `<html><body>
				<a data-hovercard-type="user" href="/dave">dave</a>
			</body></html>`)
		case tab == "following":
			fmt.Fprint(w, `<html><body>
				<a data-hovercard-type="user" href="/bob">bob</a>
				<a data-hovercard-type="user" href="/carol/">carol</a>
			</body></html>`)
		default:
			t.Fatalf("unexpected request: %s", r.URL.String())
		}
	})
	friends, err := ListUserFriends(context.Background(), c, "alice", true, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Bob", "dave", "carol"}
	if !reflect.DeepEqual(friends, want) {
		t.Fatalf("got %v want %v", friends, want)
	}
	if len(requests) != 3 {
		t.Fatalf("expected 3 requests, got %v", requests)
	}
}

func TestListUserFriendsHTMLSkipsDisabledRelations(t *testing.T) {
	calls := 0
	c := testWebServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("tab") != "following" {
			t.Fatalf("unexpected tab: %s", r.URL.String())
		}
		fmt.Fprint(w, `<a data-hovercard-type="user" href="/carol">carol</a>`)
	})
	friends, err := ListUserFriends(context.Background(), c, "alice", false, true)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !reflect.DeepEqual(friends, []string{"carol"}) {
		t.Fatalf("calls=%d friends=%v", calls, friends)
	}
}
