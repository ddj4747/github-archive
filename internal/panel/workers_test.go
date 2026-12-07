package panel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWorkersReportsBackgroundProgress(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, "config.yaml")
	body := "token_env: UNUSED\ndata_root: '" + filepath.ToSlash(filepath.Join(root, "data")) + "'\nrepositories:\n  - owner: octocat\n    name: one\nusers: []\n"
	if err := os.WriteFile(cfg, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	now := time.Now().UTC()
	recent, old := now.Add(-time.Hour).Format(time.RFC3339), now.Add(-48*time.Hour).Format(time.RFC3339)
	plan := `{"updated_at":"` + now.Format(time.RFC3339Nano) + `","workers":4,"friend_targets":2,"friend_period_seconds":3600,"repositories_busy":1,"running":[{"kind":"repository","target":"octocat/one","reason":"friend rotation","friend":true,"started":"` + now.Add(-4*time.Second).Format(time.RFC3339Nano) + `"}]}`
	_, err = p.db.Exec(`INSERT INTO poll_cursors VALUES
			('service:heartbeat',?1),('service:worker_state','running'),('service:schedule',?2),
			('friend-check:alice',?3),('friend-check:old',?4);
		INSERT INTO commit_user_queue VALUES
			('octocat','two',1,'running',0,0,''),
			('octocat','three',1,'pending',0,0,''),
			('octocat','four',1,'failed',1,0,'mirror_unavailable');
		INSERT INTO commit_user_commits VALUES ('octocat','two','abc','subject');
		INSERT INTO commit_user_pushes VALUES ('octocat','two','9','alice',?3,'','head','{}',0);
		INSERT INTO ref_tip_dates VALUES ('octocat','one','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',?3);
		INSERT INTO ref_changes VALUES ('octocat','one','refs/heads/old','','bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','create');
		DELETE FROM ref_observations WHERE new_sha='bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'`,
		now.Format(time.RFC3339Nano), plan, recent, old)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.credentialDB.Exec(`INSERT INTO credential_queue VALUES
			('octocat','one',1,'running',0,0,''),
			('octocat','two',1,'completed',0,0,''),
			('octocat','three',1,'failed',1,0,'git_read_failed');
		INSERT INTO credential_commits(owner,name,sha) VALUES ('octocat','one','abc'),('octocat','one','def')`)
	if err != nil {
		t.Fatal(err)
	}

	w := request(t, p, "GET", "/api/workers", "localhost:8765", "", "")
	var got workersStatus
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
		t.Fatalf("workers: %d %s", w.Code, w.Body.String())
	}
	if !got.Collector.Running || got.Collector.State != "running" {
		t.Fatalf("collector: %+v", got.Collector)
	}
	if got.Schedule == nil || got.Schedule.FriendTargets != 2 || len(got.Schedule.Running) != 1 || got.Schedule.Running[0].Target != "octocat/one" {
		t.Fatalf("schedule: %+v", got.Schedule)
	}
	if got.Credentials.Running != 1 || got.Credentials.Completed != 1 || got.Credentials.Failed != 1 || got.Credentials.Commits != 2 ||
		len(got.Credentials.Active) != 1 || got.Credentials.Active[0].Commits != 2 || got.Credentials.Errors[0].Label != "git_read_failed" {
		t.Fatalf("credentials: %+v", got.Credentials)
	}
	// The ref change also queues its repository, so two jobs are waiting.
	if got.CommitUsers.Running != 1 || got.CommitUsers.Pending != 2 || got.CommitUsers.Failed != 1 || got.CommitUsers.Commits != 1 || got.PushesQueued != 1 ||
		got.CommitUsers.Active[0].Name != "two" || got.CommitUsers.Active[0].Commits != 1 {
		t.Fatalf("commit users: %+v pushes=%d", got.CommitUsers, got.PushesQueued)
	}
	if got.RefDates.Indexed != 1 || got.RefDates.Unresolved != 1 {
		t.Fatalf("ref dates: %+v", got.RefDates)
	}
	if got.FriendChecks.Checked != 2 || got.FriendChecks.CheckedDay != 1 || got.FriendChecks.Last != recent {
		t.Fatalf("friend checks: %+v", got.FriendChecks)
	}
}
