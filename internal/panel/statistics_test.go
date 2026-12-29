package panel

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReportDistinctIdentitiesAndBoundaries(t *testing.T) {
	p, _ := credentialPanel(t)
	now := time.Date(2026, 1, 3, 21, 0, 0, 0, time.UTC)
	_, err := p.db.Exec(`INSERT INTO commit_user_evidence VALUES
		('O','R','shared','committer','c','c','2026-01-03T18:30:00Z','git','',''),
		('O','R','shared','author','name','author','2020-03-01','git','',''),
		('o','fork','shared','author','alias','author','2019-03-01','git','',''),
		('o','fork','shared','committer','c','c','2026-01-03T18:30:00Z','git','',''),
		('o','r','future','committer','c','c','2026-01-03T21:00:00.001Z','git','','');
		INSERT INTO activity_events VALUES
		('s1','a','PushEvent','Actor','o','r','2026-01-03T21:00:00Z','{}'),
		('s2','a','PushEvent','actor','O','R','2026-01-03T21:00:00Z','{}'),
		('s1','old','PushEvent','','o','r','2026-01-02T21:00:00Z','{}')`)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 15 {
		name := fmt.Sprintf("name%02d", i)
		if _, err := p.db.Exec(`INSERT INTO activity_events VALUES('s',?1,'WatchEvent',?1,'o',?1,'2026-01-03T20:00:00Z','{}')`, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.activity.load(t.Context(), p.reports[0], p.reports[1]); err != nil {
		t.Fatal(err)
	}
	s, err := p.computeStatistics(t.Context(), statRanges["24h"].period("24h", 330, now), 330, "", now)
	if err != nil {
		t.Fatal(err)
	}
	if s.Heatmap[0][0] != 1 || s.Summary["commits_day"] != 1 || s.Summary["events_day"] != 17 || s.Summary["events_hour"] != 16 || s.Summary["active_people"] != 16 || s.Summary["active_repositories"] != 17 {
		t.Fatalf("unexpected distinct or time window counts %+v, Sunday midnight %d", s.Summary, s.Heatmap[0][0])
	}
	if len(s.TopAuthors) != 1 || s.TopAuthors[0] != (statAuthor{Name: "alias", Email: "author", Commits: 1}) {
		t.Fatalf("author aggregation %+v", s.TopAuthors)
	}
	if len(s.TopActors) != 10 || len(s.TopRepositories) != 10 || s.TopRepositories[0] != (statRepository{Owner: "O", Name: "R", Events: 1, Commits: 1}) || s.TopRepositories[1].Name != "fork" || s.TopRepositories[9].Name != "name07" {
		t.Fatalf("ranking %+v %+v", s.TopActors, s.TopRepositories)
	}
}

func TestStatisticsSummarizesRecentActivity(t *testing.T) {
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
	at := func(d time.Duration) string { return sqlTime(now.Add(-d)) }
	_, err = p.db.Exec(`INSERT INTO activity_events VALUES
			('repo:octocat/one','1','PushEvent','alice','octocat','one',?1,'{}'),
			('user:alice','1','PushEvent','alice','octocat','one',?1,'{}'),
			('repo:octocat/one','2','IssuesEvent','bob','octocat','one',?2,'{}'),
			('repo:octocat/one','3','PushEvent','bob','octocat','one',?3,'{}');
		INSERT INTO ref_changes VALUES
			('octocat','one','refs/heads/main','','a1','create'),
			('octocat','one','refs/heads/old','','b1','create'),
			('octocat','one','refs/heads/main','a1','a2','fast_forward'),
			('octocat','one','refs/heads/topic','','c1','create'),
			('octocat','one','refs/heads/main','a2','a3','force_push'),
			('octocat','one','refs/heads/old','b1','','delete');
		UPDATE ref_observations SET detected_at=?4 WHERE new_sha IN ('a1','b1');
		UPDATE ref_observations SET detected_at=?2 WHERE new_sha IN ('a2','c1');
		UPDATE ref_observations SET detected_at=?1 WHERE new_sha IN ('a3','');
		INSERT INTO commit_user_evidence VALUES
			('octocat','one','s1','committer','Alice','alice@example.com',?1,'git','',''),
			('octocat','one','s1','author','Alice','alice@example.com',?1,'git','',''),
			('octocat','one','s2','committer','Alice','alice@example.com',?2,'git','',''),
			('octocat','one','s2','author','Bob','bob@example.com',?2,'git','',''),
			('octocat','one','s3','committer','Alice','alice@example.com',?3,'git','','');
		INSERT INTO poll_cursors VALUES ('service:schedule','{"workers":4,"friend_targets":2900,"friend_period_seconds":7200}')`,
		at(10*time.Minute), at(5*time.Hour), at(3*24*time.Hour), at(6*time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	var day statistics
	w := request(t, p, "GET", "/api/statistics?range=24h&tz=60", "localhost:8765", "", "")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &day) != nil {
		t.Fatalf("statistics: %d %s", w.Code, w.Body.String())
	}
	want := map[string]int{"commits_hour": 1, "commits_day": 2, "events_hour": 1, "events_day": 2, "pushes_hour": 1,
		"ref_changes_hour": 2, "ref_changes_day": 4, "force_pushes": 1, "deletions": 1, "active_people": 2, "active_repositories": 1}
	for key, value := range want {
		if day.Summary[key] != value {
			t.Errorf("summary %s = %d, want %d (initial mirror creates excluded): %v", key, day.Summary[key], value, day.Summary)
		}
	}
	if len(day.Series) != 24 || day.BucketSeconds != 3600 {
		t.Fatalf("hourly series: %d buckets of %ds", len(day.Series), day.BucketSeconds)
	}
	total := 0
	for _, b := range day.Series {
		total += b.Commits
	}
	if total != 2 || len(day.RecentRewrites) != 2 || day.RecentRewrites[0].Kind == "create" {
		t.Fatalf("series commits %d, rewrites %+v", total, day.RecentRewrites)
	}
	if len(day.TopAuthors) != 2 || day.TopRepositories[0].Name != "one" || day.TopRepositories[0].RefChanges != 4 {
		t.Fatalf("top lists: %+v %+v", day.TopAuthors, day.TopRepositories)
	}
	if s := day.Polling.Schedule; s == nil || s.FriendTargets != 2900 || s.FriendPeriodSec != 7200 {
		t.Fatalf("schedule: %+v", s)
	}

	var month statistics
	w = request(t, p, "GET", "/api/statistics?range=30d", "localhost:8765", "", "")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &month) != nil || month.Summary["active_people"] != 2 || len(month.Series) != 30 {
		t.Fatalf("monthly statistics: %d %s", w.Code, w.Body.String())
	}
	if w = request(t, p, "GET", "/api/statistics?range=5y", "localhost:8765", "", ""); w.Code != 400 {
		t.Fatalf("unsupported range: %d", w.Code)
	}
}
