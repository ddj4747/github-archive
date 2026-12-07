package poll

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"githubarchive/internal/github"
	"githubarchive/internal/model"
	"githubarchive/internal/store"
)

func TestFriendPeriodFollowsTargetCountAndPollSpeed(t *testing.T) {
	for _, c := range []struct {
		items   int
		avg     time.Duration
		workers int
		want    time.Duration
	}{
		{1, 0, 4, time.Hour},
		{2400, 0, 4, time.Hour},
		{4800, 0, 4, 2 * time.Hour},
		{10000, 0, 4, 10000 * 1500 * time.Millisecond},
		// 4 s polls on 4 workers: each friend slot takes 2 s, half the capacity.
		{3000, 4 * time.Second, 4, 100 * time.Minute},
		{3000, 4 * time.Second, 1, 400 * time.Minute},
	} {
		if got := friendPeriod(c.items, friendShare(c.avg, c.workers)); got != c.want {
			t.Errorf("friendPeriod(%d, avg %s, %d workers) = %s, want %s", c.items, c.avg, c.workers, got, c.want)
		}
	}
}

func stubTargets(t *testing.T) {
	oldUser, oldAuth, oldRepo, oldDiscovery := runUser, runAuthenticatedUser, runRepo, runDiscovery
	t.Cleanup(func() { runUser, runAuthenticatedUser, runRepo, runDiscovery = oldUser, oldAuth, oldRepo, oldDiscovery })
	runDiscovery = func(context.Context, model.User, *store.Store, *github.Client) (bool, error) { return false, nil }
}

func runFor(t *testing.T, root string, users []model.User, db *store.Store, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	if err := Run(ctx, root, nil, users, "secret", db, nil); err != nil {
		t.Fatal(err)
	}
}

func TestSelectedPeopleRunFirstAndFriendsArePaced(t *testing.T) {
	stubTargets(t)
	root := t.TempDir()
	db, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InTx(func(tx *store.Tx) error {
		for _, name := range []string{"a", "b", "c"} {
			if err := tx.UpsertDiscovered("friend", name, "friend"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var order []string
	runUser = func(_ context.Context, _, _ string, u model.User, _ *store.Store, _ *github.Client) error {
		order = append(order, "feed:"+u.Login)
		return nil
	}
	repos := make(chan string, 10)
	runRepo = func(_ context.Context, _, _ string, r model.Repository, _ *store.Store, _ *github.Client) error {
		repos <- r.Name
		return nil
	}
	runFor(t, root, []model.User{
		{Login: "friend", PollInterval: time.Second, DiscoverRepositories: true, AutoAdded: true, AutoAddedDepth: 1},
		{Login: "picked", PollInterval: time.Hour},
	}, db, 500*time.Millisecond)
	close(repos)
	if len(order) == 0 || order[0] != "feed:picked" {
		t.Fatalf("selected feed did not run first: %v", order)
	}
	// Five friend jobs share a one-hour rotation, so only the first slot is due.
	friendRuns := len(repos)
	for _, entry := range order {
		if entry == "feed:friend" {
			friendRuns++
		}
	}
	if friendRuns != 1 {
		t.Fatalf("friend rotation was not paced: feeds=%v repos=%d", order, len(repos))
	}
	raw, err := db.GetCursor(store.ScheduleFeed)
	var plan store.Schedule
	if err != nil || json.Unmarshal([]byte(raw), &plan) != nil || plan.FriendTargets != 5 || plan.SelectedTargets != 1 || plan.FriendPeriodSec != 3600 {
		t.Fatalf("schedule not published: %q %v", raw, err)
	}
}

func TestPublishedActivityShowsRunningAndRecentJobs(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	s := &scheduler{db: db, workers: 4, free: 3, friends: 2, period: time.Hour, startedAt: now.Add(-time.Hour)}
	s.jobs = []*job{
		{kind: repoJob, name: "repository", target: "o/busy", busy: true, reason: "activity in feed", started: now.Add(-time.Second)},
		{kind: repoJob, name: "repository", target: "o/fresh", friend: true, last: now.Add(-10 * time.Minute)},
		{kind: repoJob, name: "repository", target: "o/never", friend: true},
		{kind: repoJob, name: "repository", target: "o/due", interval: time.Minute, last: now.Add(-2 * time.Minute)},
		{kind: repoJob, name: "repository", target: "o/later", interval: time.Hour, last: now.Add(-2 * time.Minute)},
	}
	s.history = []finishedJob{{at: now.Add(-2 * time.Hour), kind: "repository"}}
	s.record(&job{name: "feed", target: "picked", reason: "selected interval", started: now.Add(-2 * time.Second), last: now.Add(-time.Second), failed: true})
	s.publish(now)

	raw, err := db.GetCursor(store.ScheduleFeed)
	var plan store.Schedule
	if err != nil || json.Unmarshal([]byte(raw), &plan) != nil {
		t.Fatalf("schedule not published: %q %v", raw, err)
	}
	if len(plan.Running) != 1 || plan.Running[0].Target != "o/busy" || plan.Running[0].Reason != "activity in feed" {
		t.Fatalf("running jobs: %+v", plan.Running)
	}
	if plan.FriendFresh != 1 || plan.SelectedDue != 1 || plan.RepositoriesBusy != 1 {
		t.Fatalf("progress: fresh=%d due=%d busy=%d", plan.FriendFresh, plan.SelectedDue, plan.RepositoriesBusy)
	}
	if len(plan.Recent) != 1 || !plan.Recent[0].Failed || plan.Recent[0].DurationMs != 1000 {
		t.Fatalf("recent jobs: %+v", plan.Recent)
	}
	if len(plan.LastHour) != 1 || plan.LastHour[0] != (store.ScheduleCount{Kind: "feed", Done: 1, Failed: 1}) || len(s.history) != 1 {
		t.Fatalf("hourly counts must drop older polls: %+v history=%d", plan.LastHour, len(s.history))
	}
}

func TestSelectedFeedTriggersMovedRepository(t *testing.T) {
	stubTargets(t)
	root := t.TempDir()
	db, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InTx(func(tx *store.Tx) error { return tx.UpsertDiscovered("picked", "app", "picked") }); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkDiscoveredPolled("picked", "app", time.Now()); err != nil {
		t.Fatal(err)
	}
	runUser = func(_ context.Context, _, _ string, u model.User, db *store.Store, _ *github.Client) error {
		_, err := db.InsertEvent(model.ActivityEvent{Scope: model.UserScope(u.Login), EventID: "1", Type: "PushEvent", Login: u.Login, RepoOwner: "Picked", RepoName: "App", At: time.Now(), Raw: "{}"})
		return err
	}
	polled := make(chan string, 4)
	runRepo = func(_ context.Context, _, _ string, r model.Repository, _ *store.Store, _ *github.Client) error {
		polled <- r.Name
		return nil
	}
	runFor(t, root, []model.User{{Login: "picked", PollInterval: time.Hour, DiscoverRepositories: true}}, db, 500*time.Millisecond)
	close(polled)
	if got := <-polled; got != "app" {
		t.Fatalf("recently polled repository was not triggered by its push: %q", got)
	}
	if extra, ok := <-polled; ok {
		t.Fatalf("unexpected extra poll %q", extra)
	}
}

func TestUnchangedRemoteSkipsFetch(t *testing.T) {
	oldFetch, oldRead, oldDiff, oldWrite, oldEvents, oldSame := fetchMirror, readSnapshot, diffRefs, writeSnapshot, repoEvents, remoteUnchanged
	defer func() {
		fetchMirror, readSnapshot, diffRefs, writeSnapshot, repoEvents, remoteUnchanged = oldFetch, oldRead, oldDiff, oldWrite, oldEvents, oldSame
	}()
	snapshot := map[string]string{"refs/heads/main": "0123456789012345678901234567890123456789"}
	readSnapshot = func(string) (map[string]string, error) { return snapshot, nil }
	remoteUnchanged = func(_ context.Context, _, _, _ string, previous map[string]string) (bool, error) {
		return previous["refs/heads/main"] == snapshot["refs/heads/main"], nil
	}
	fetchMirror = func(context.Context, string, string, string) error {
		t.Error("fetch ran for an unchanged remote")
		return nil
	}
	diffRefs = func(context.Context, string, string, string, model.Repository, map[string]string) ([]model.RefChange, map[string]string, error) {
		t.Error("diff ran for an unchanged remote")
		return nil, nil, nil
	}
	var written map[string]string
	writeSnapshot = func(_ string, s map[string]string) error { written = s; return nil }
	repoEvents = func(context.Context, *github.Client, string, string, string) ([]github.Event, string, error) {
		return nil, "", nil
	}
	root := t.TempDir()
	db, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r := model.Repository{Owner: "octocat", Name: "same"}
	if err := PollRepo(context.Background(), root, "secret", r, db, nil); err != nil {
		t.Fatal(err)
	}
	if written["refs/heads/main"] != snapshot["refs/heads/main"] {
		t.Fatalf("snapshot not preserved: %v", written)
	}
	if c, _ := db.GetCursor(model.RefsFeed(r.Owner, r.Name)); c == "" {
		t.Fatal("successful ref check did not record its time")
	}
}
