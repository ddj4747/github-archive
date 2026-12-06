package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"githubarchive/internal/model"
)

func TestCommitUserSchemaHistoricalBackfillAndQueueFencing(t *testing.T) {
	ctx := context.Background()
	db, err := openDatabase(filepath.Join(t.TempDir(), "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// A pre-feature archive, including the same event in two feeds.
	for _, q := range []string{
		`CREATE TABLE activity_events(scope TEXT,event_id TEXT,event_type TEXT,login TEXT,repo_owner TEXT,repo_name TEXT,at TEXT,raw TEXT,PRIMARY KEY(scope,event_id))`,
		`INSERT INTO activity_events VALUES('repo:o/r','1','PushEvent','actor','o','r','2020-01-01T00:00:00Z','{"payload":{}}')`,
		`INSERT INTO activity_events SELECT 'user:actor',event_id,event_type,login,repo_owner,repo_name,at,raw FROM activity_events`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := Apply(db); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: db}
	j, ok, err := s.ClaimCommitUsers(ctx, time.Now())
	if err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	pushes, err := s.CommitUserPushes(ctx, "o", "r", "")
	if err != nil || len(pushes) != 1 {
		t.Fatalf("backfill %v %v", pushes, err)
	}
	// Opening/applying schema must not steal running jobs.
	if err := Apply(db); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ClaimCommitUsers(ctx, time.Now()); err != nil || ok {
		t.Fatalf("Open recovered a job: %v %v", ok, err)
	}
	if _, err := s.InsertEvent(model.ActivityEvent{Scope: "repo:o/r", EventID: "2", Type: "PushEvent", Login: "actor", RepoOwner: "o", RepoName: "r", At: time.Now(), Raw: `{"payload":{}}`}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishCommitUsers(ctx, j, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	j, ok, err = s.ClaimCommitUsers(ctx, time.Now())
	if err != nil || !ok {
		t.Fatalf("generation lost: %v %v", ok, err)
	}
	if err := s.RecoverCommitUserJobs(ctx); err != nil {
		t.Fatal(err)
	}
	j, ok, err = s.ClaimCommitUsers(ctx, time.Now())
	if err != nil || !ok {
		t.Fatalf("recovery: %v %v", ok, err)
	}
	if err := s.FinishCommitUsers(ctx, j, "mirror_unavailable", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok, err = s.ClaimCommitUsers(ctx, time.Now()); err != nil || ok {
		t.Fatalf("retry was not delayed: %v %v", ok, err)
	}
	if _, err := db.Exec(`INSERT INTO discovered_repositories VALUES('other','repo','person','')`); err != nil {
		t.Fatal(err)
	}
	if _, ok, err = s.ClaimCommitUsers(ctx, time.Now()); err != nil || !ok {
		t.Fatalf("discovered trigger %v %v", ok, err)
	}
}

func TestCommitUserQueryAliasesSearchPaginationAndCredentialIndependence(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sha := strings.Repeat("a", 40)
	c := CommitUserCommit{SHA: sha, Subject: "fixture", Identities: []CommitUserIdentity{
		{Name: "Alias A", Email: "Person@example.invalid", Role: "author", At: "2020-01-01T01:00:00+01:00"},
		{Name: "Alias B", Email: "other@example.invalid", Role: "committer", At: "2020-01-02T00:00:00Z"},
	}}
	if err := s.SaveCredentialCommit(ctx, "o", "r", sha, nil, true); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.SaveCommitUserCommit(ctx, "o", "r", c); err != nil {
			t.Fatal(err)
		}
	}
	// Same display name, different exact email, must remain distinct.
	c.SHA = strings.Repeat("b", 40)
	c.Identities = []CommitUserIdentity{{Name: "Alias A", Email: "person@example.invalid", Role: "author", At: "2021-01-01T00:00:00Z"}}
	if err := s.SaveCommitUserCommit(ctx, "o", "r", c); err != nil {
		t.Fatal(err)
	}
	p := CommitUserPush{EventID: "1", Login: "Pusher", At: "2022-01-01T00:00:00Z"}
	for range 2 {
		if err := s.SaveCommitUserPush(ctx, "o", "r", p, []CommitUserCommit{{SHA: sha}, {SHA: c.SHA}}, false); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.ListCommitUsers(ctx, "other@example", "pusher", 1, 0)
	if err != nil || page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("search %+v %v", page, err)
	}
	u := page.Items[0]
	if len(u.Emails) != 3 || u.Commits != 2 || u.Name != "pusher" || u.FirstSeen != "2022-01-01T00:00:00.000Z" {
		t.Fatalf("pusher metadata %+v", u)
	}
	page, err = s.ListCommitUsers(ctx, "alias", "identity", 1, 1)
	if err != nil || page.Total != 3 || len(page.Items) != 1 {
		t.Fatalf("identity paging %+v %v", page, err)
	}
	firstID := page.Items[0].ID
	again, err := s.ListCommitUsers(ctx, "alias", "identity", 1, 1)
	if err != nil || again.Items[0].ID != firstID {
		t.Fatalf("unstable page %+v %v", again, err)
	}
	page, err = QueryCommitUsers(ctx, s.db, "o/r", "all", 100, 0)
	if err != nil || page.Total != 4 || page.IndexedCommits != 2 {
		t.Fatalf("repo filter %+v %v", page, err)
	}
	// No identity operation depends on the credential DB after opening.
	if err := s.credentials.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListCommitUsers(ctx, "", "", 100, 0); err != nil {
		t.Fatal(err)
	}
}

func TestCommitUserEventEvidenceDoesNotCompleteGitCommit(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sha := strings.Repeat("c", 40)
	p := CommitUserPush{EventID: "x", Login: "actor", At: "2020-01-01T00:00:00Z"}
	c := CommitUserCommit{SHA: sha, Subject: "old event subject", Identities: []CommitUserIdentity{{Name: "Old Name", Email: "old@example.invalid", Role: "author"}}}
	for range 2 {
		if err := s.SaveCommitUserPush(ctx, "o", "r", p, []CommitUserCommit{c}, false); err != nil {
			t.Fatal(err)
		}
	}
	if done, err := s.CommitUserIndexed(ctx, "o", "r", sha); err != nil || done {
		t.Fatalf("event marked Git indexed %v %v", done, err)
	}
	page, err := s.ListCommitUsers(ctx, "old@example", "", 100, 0)
	if err != nil || page.Total != 2 || page.IndexedCommits != 0 {
		t.Fatalf("event evidence %+v %v", page, err)
	}
	var subject, source string
	if err := s.db.QueryRow(`SELECT subject,source FROM commit_user_evidence`).Scan(&subject, &source); err != nil || subject != "old event subject" || source != "event" {
		t.Fatalf("source %q %q %v", subject, source, err)
	}
	c.Identities[0].Role = "committer"
	c.Identities[0].At = "2019-01-01T00:00:00Z"
	if err := s.SaveCommitUserCommit(ctx, "o", "r", c); err != nil {
		t.Fatal(err)
	}
	page, err = s.ListCommitUsers(ctx, "old@example", "identity", 100, 0)
	if err != nil || page.Items[0].Commits != 1 || len(page.Items[0].Emails[0].Roles) != 2 {
		t.Fatalf("evidence dedup %+v %v", page, err)
	}
}

func TestCommitUsersSurviveScannerDatabaseReplacement(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetCursor("repo-events:o/r", "original-cursor"); err != nil {
		t.Fatal(err)
	}
	if err := s.EnqueueCommitUsers(ctx, "o", "r"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ClaimCommitUsers(ctx, time.Now()); err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	c := CommitUserCommit{SHA: strings.Repeat("a", 40), Identities: []CommitUserIdentity{{Name: "Same Name", Email: "first@example.invalid", Role: "author"}}}
	if err := s.SaveCommitUserCommit(ctx, "o", "r", c); err != nil {
		t.Fatal(err)
	}
	// Unknown email names remain separate from known-email identities.
	c.SHA = strings.Repeat("b", 40)
	c.Identities[0].Email = ""
	if err := s.SaveCommitUserCommit(ctx, "o", "r", c); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "credentials.sqlite")); err != nil {
		t.Fatal(err)
	}
	s, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p, err := s.ListCommitUsers(ctx, "", "identity", 100, 0)
	if err != nil || p.Total != 2 || p.IndexedCommits != 2 || p.Queue.Running != 1 {
		t.Fatalf("scanner replacement or Open changed archive %+v %v", p, err)
	}
	if cursor, err := s.GetCursor("repo-events:o/r"); err != nil || cursor != "original-cursor" {
		t.Fatalf("archive cursor changed %q %v", cursor, err)
	}
	if err := s.RecoverCommitUserJobs(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ClaimCommitUsers(ctx, time.Now()); err != nil || !ok {
		t.Fatalf("collector-only recovery %v %v", ok, err)
	}
}
