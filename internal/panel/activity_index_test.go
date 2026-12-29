package panel

import (
	"encoding/json"
	"math"
	"net/url"
	"testing"
	"time"
)

func TestStatisticsPeriodsFiltersAndComparison(t *testing.T) {
	p, _ := credentialPanel(t)
	if _, err := p.db.Exec(`INSERT INTO commit_user_evidence VALUES
		('Acme','one','c1','committer','x','x@x','2024-03-10T12:00:00Z','git','',''),
		('Acme','one','c1','author','Ann','ann@one.example','2024-03-01T12:00:00Z','git','',''),
		('fork','one','c1','committer','x','x@x','2024-03-10T12:00:00Z','git','',''),
		('fork','one','c1','author','Ann','ann@one.example','2024-03-01T12:00:00Z','git','',''),
		('acme','two','c2','committer','x','x@x','2024-03-11T23:30:00Z','git','',''),
		('acme','two','c2','author','Ben','ben@two.example','2024-03-11T23:30:00Z','git','',''),
		('acme','one','c3','committer','x','x@x','2024-03-08T01:00:00Z','git','',''),
		('acme','one','c3','author','Ann','ann@one.example','2024-03-08T01:00:00Z','git','',''),
		('acme','one','c4','author','Undated','nobody@one.example','2024-03-10T01:00:00Z','event','1','');
		INSERT INTO activity_events VALUES
		('repo:acme/one','1','PushEvent','Zoe','acme','one','2024-03-10T10:00:00Z','{}'),
		('user:zoe','1','PushEvent','Zoe','acme','one','2024-03-10T10:00:00Z','{}'),
		('user:zoe','2','WatchEvent','zoe','acmecorp','one','2024-03-10T10:00:00Z','{}'),
		('user:zoe','3','WatchEvent','zoe','acme','one','not a date','{}')`); err != nil {
		t.Fatal(err)
	}
	read := func(query string) statistics {
		t.Helper()
		w := request(t, p, "GET", "/api/statistics?"+query, "localhost:8765", "", "")
		var s statistics
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &s) != nil {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body.String())
		}
		return s
	}
	// Old periods need the complete index, which also knows first commits.
	s := read("range=custom&from=2024-03-10&to=2024-03-11")
	if len(s.Series) != 48 || s.BucketSeconds != 3600 || s.From != "2024-03-10T00:00:00Z" || s.Totals.Commits != 2 || s.Totals.Events != 2 || s.Totals.Pushes != 1 {
		t.Fatalf("custom period: %+v", s.Totals)
	}
	if s.Previous.Commits != 1 || s.PreviousSeries[1].Commits != 1 || s.Previous.Authors != 1 || s.Series[12].Commits != 1 {
		t.Fatalf("previous period: %+v", s.Previous)
	}
	if s.Totals.Authors != 2 || s.NewAuthors == nil || *s.NewAuthors != 1 || len(s.EmailDomains) != 2 || s.Totals.Repositories != 4 {
		t.Fatalf("authors: %+v new %v domains %v", s.Totals, s.NewAuthors, s.EmailDomains)
	}
	if s := read("range=custom&from=2024-03-10&to=2024-03-11&repository=ACME"); s.Totals.Commits != 2 || s.Totals.Events != 1 || s.Totals.Repositories != 2 {
		t.Fatalf("owner filter: %+v", s.Totals)
	}
	if s := read("range=custom&from=2024-03-10&to=2024-03-11&repository=fork%2Fone"); s.Totals.Commits != 1 || s.Totals.Events != 0 {
		t.Fatalf("repository filter: %+v", s.Totals)
	}
	if s := read("range=custom&from=2024-03-12&to=2024-03-12&tz=60"); s.Totals.Commits != 1 || s.Series[0].Commits != 1 || s.Heatmap[2][0] != 1 {
		t.Fatalf("local day: %+v", s.Totals)
	}
	if s := read("range=custom&from=2020-01-01&to=2024-12-31"); len(s.Series) > 125 || s.Totals.Commits != 3 {
		t.Fatalf("long period: %d buckets, %+v", len(s.Series), s.Totals)
	}
	if s := read("range=1y"); len(s.Series) != 53 || len(s.PreviousSeries) != 53 {
		t.Fatalf("year: %d buckets", len(s.Series))
	}
	for _, query := range []string{"range=custom", "range=custom&from=2024-03-11&to=2024-03-10", "range=custom&from=2000-01-01&to=2024-01-01",
		"range=custom&from=2999-01-01&to=2999-01-02", "range=7d&repository=" + url.QueryEscape("a/b/c"), "range=7d&tz=x"} {
		if w := request(t, p, "GET", "/api/statistics?"+query, "localhost:8765", "", ""); w.Code != 400 {
			t.Errorf("%s: %d", query, w.Code)
		}
	}
}

func TestActivityIndexFollowsNewRows(t *testing.T) {
	p, _ := credentialPanel(t)
	if err := p.activity.load(t.Context(), p.reports[0], p.reports[1]); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	totals := func() statTotals {
		t.Helper()
		if err := p.activity.update(t.Context(), p.reports[2]); err != nil {
			t.Fatal(err)
		}
		return p.activity.summarize(statRanges["7d"].period("7d", 0, now), 0, "", now).Totals
	}
	if got := totals(); got != (statTotals{}) {
		t.Fatalf("empty archive: %+v", got)
	}
	at := sqlTime(now.Add(-time.Hour))
	insert := func(q string) {
		t.Helper()
		if _, err := p.db.Exec(q, at); err != nil {
			t.Fatal(err)
		}
	}
	// An author can arrive before the committer that dates the commit.
	insert(`INSERT INTO commit_user_evidence VALUES('o','r','a','author','A','a@a',?1,'event','1','')`)
	if got := totals(); got.Commits != 0 {
		t.Fatalf("undated commit counted: %+v", got)
	}
	insert(`INSERT INTO commit_user_evidence VALUES('o','r','a','committer','A','a@a',?1,'git','','')`)
	insert(`INSERT INTO activity_events VALUES('s','1','PushEvent','a','o','r',?1,'{}')`)
	insert(`INSERT INTO ref_changes SELECT 'o','r','main','x','y','force_push' WHERE ?1<>''`)
	want := statTotals{Commits: 1, Events: 1, Pushes: 1, RefChanges: 1, ForcePushes: 1, People: 1, Authors: 1, Repositories: 1}
	now = time.Now().UTC()
	if got := totals(); got != want {
		t.Fatalf("new rows: %+v", got)
	}
	// Loading again after an interruption must not count anything twice.
	p.activity.coverage.Store(math.MaxInt64)
	if err := p.activity.load(t.Context(), p.reports[0], p.reports[1]); err != nil {
		t.Fatal(err)
	}
	if got := totals(); got != want {
		t.Fatalf("repeated load: %+v", got)
	}
}

func TestActivityCalendar(t *testing.T) {
	p, _ := credentialPanel(t)
	now := time.Now().UTC()
	if _, err := p.db.Exec(`INSERT INTO commit_user_evidence VALUES('o','r','a','committer','A','a@a',?1,'git','',''),
		('o','fork','a','committer','A','a@a',?1,'git','',''),('o','r','b','committer','A','a@a',?2,'git','','')`,
		sqlTime(now.Add(-time.Second)), sqlTime(now.AddDate(-2, 0, 0))); err != nil {
		t.Fatal(err)
	}
	w := request(t, p, "GET", "/api/activity-calendar?tz=0", "localhost:8765", "", "")
	var body struct{ Days []calendarDay }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	first, err := time.Parse(time.DateOnly, body.Days[0].Date)
	total := 0
	for _, d := range body.Days {
		total += d.Commits
	}
	if err != nil || first.Weekday() != time.Monday || len(body.Days) < 365 || len(body.Days) > 371 || total != 1 {
		t.Fatalf("calendar of %d days from %v with %d commits", len(body.Days), first, total)
	}
	if w := request(t, p, "GET", "/api/activity-calendar?tz=9999", "localhost:8765", "", ""); w.Code != 400 {
		t.Fatalf("invalid zone: %d", w.Code)
	}
}
