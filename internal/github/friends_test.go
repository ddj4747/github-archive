package github

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"
)

func TestGetUserProfile(t *testing.T) {
	c, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users/alice" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("public profile lookup should not send credentials")
		}
		fmt.Fprint(w, `{"login":"alice","type":"User","followers":12,"following":8}`)
	})
	c.token = ""
	profile, err := GetUserProfile(context.Background(), c, " alice ")
	if err != nil {
		t.Fatal(err)
	}
	if profile.Login != "alice" || profile.Followers != 12 || profile.Following != 8 {
		t.Fatalf("unexpected profile: %+v", profile)
	}
	if _, err := GetUserProfile(context.Background(), c, "../bad"); err == nil {
		t.Fatal("invalid login accepted")
	}
}

func TestGetUserProfileRateLimitReturnsWithoutRetry(t *testing.T) {
	calls := 0
	c, _ := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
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

func TestListUserFriendsDeduplicatesAndFilters(t *testing.T) {
	var paths []string
	c, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
		switch r.URL.Path {
		case "/users/alice/followers":
			fmt.Fprint(w, `[{"login":"Bob","type":"User"},{"login":"alice","type":"User"},{"login":"org1","type":"Organization"},{"login":"../bad","type":"User"}]`)
		case "/users/alice/following":
			fmt.Fprint(w, `[{"login":"bob","type":"User"},{"login":"carol","type":"User"},{"login":"bot1","type":"Bot"}]`)
		default:
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
	})
	friends, err := ListUserFriends(context.Background(), c, "alice", true, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Bob", "carol"}
	if !reflect.DeepEqual(friends, want) {
		t.Fatalf("got %v want %v", friends, want)
	}
	if len(paths) != 2 {
		t.Fatalf("expected 2 requests, got %v", paths)
	}
}

func TestListUserFriendsSkipsDisabledRelations(t *testing.T) {
	calls := 0
	c, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/users/alice/following" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		fmt.Fprint(w, `[{"login":"carol","type":"User"}]`)
	})
	friends, err := ListUserFriends(context.Background(), c, "alice", false, true)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !reflect.DeepEqual(friends, []string{"carol"}) {
		t.Fatalf("calls=%d friends=%v", calls, friends)
	}
}
