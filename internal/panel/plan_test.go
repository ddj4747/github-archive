package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
)

func TestTimelinePlans(t *testing.T) {
	p, _ := credentialPanel(t)
	for _, path := range []string{
		"recent", "?sort=newest", "?sort=oldest", "?sort=newest&kind=rewrites",
		"?sort=newest&owner=a&name=b", "?sort=newest&from=2020-01-01T00:00:00Z",
		"?sort=newest&kind=delete", "?sort=newest&kind=force_push", "?sort=newest&ref=topic",
		"?owner=a&name=b&kind=rewrites", "?sort=oldest&from=2020-01-01T00:00:00Z&include_undated=1",
	} {
		q, err := refQuery(httptest.NewRequest("GET", "/api/refs"+path, nil))
		if err != nil {
			t.Fatal(err)
		}
		if path == "recent" {
			q = recentRefQuery(nil, activityDates{direction: "DESC"})
		}
		rows, err := p.db.Query("EXPLAIN QUERY PLAN "+q.sql()+" LIMIT 21 OFFSET 0", q.args...)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for rows.Next() {
			var i, j, k int
			var detail string
			if err := rows.Scan(&i, &j, &k, &detail); err != nil {
				t.Fatal(err)
			}
			out = append(out, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		plan := strings.Join(out, " ")
		if strings.Contains(path, "owner=") {
			if !strings.Contains(plan, "SEARCH c USING INDEX") {
				t.Errorf("%s: expected repository lookup, got %s", path, plan)
			}
		} else if !strings.Contains(plan, "USING INDEX ref_") || strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
			t.Errorf("%s: expected ordered timeline, got %s", path, plan)
		}
	}
}

func TestNewestEventPageUsesOnlyOrderedIndex(t *testing.T) {
	p, _ := credentialPanel(t)
	q, args, err := eventQuery(httptest.NewRequest("GET", "/api/events?summary=1", nil), true)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	err = eachRow(t.Context(), p.db, "EXPLAIN QUERY PLAN "+q+" LIMIT 21 OFFSET 0", args, func(rows *sql.Rows) error {
		var id, parent, unused int
		var detail string
		err := rows.Scan(&id, &parent, &unused, &detail)
		plan = append(plan, detail)
		return err
	})
	if err != nil || len(plan) != 1 || !strings.Contains(plan[0], "USING COVERING INDEX event_summary_time") {
		t.Fatalf("expected one ordered covering index walk, got %v (%v)", plan, err)
	}
}

func TestPageReadsStayIndependent(t *testing.T) {
	p, _ := credentialPanel(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, db := range []*sql.DB{p.reports[0], p.reports[1], p.reports[2], p.identities, p.exports, p.searchDB, p.identityDB} {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var readOnly int
		if err := conn.QueryRowContext(ctx, "PRAGMA query_only").Scan(&readOnly); err != nil || readOnly != 1 {
			t.Fatalf("expected read-only connection: %v", err)
		}
	}
	for _, path := range []string{"stats", "events?summary=1", "refs?sort=newest", "recent-ref-changes", "targets"} {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/api/"+path, nil)
		r.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s blocked behind long reads: %d", path, w.Code)
		}
	}
}

// Count logical SQLite page fetches (hits plus misses), regardless of whether
// the OS or SQLite already has the data in memory. Navigation has exactly one
// connection. Read and reset both counters between real handler invocations.
func navigationPages(t *testing.T, db *sql.DB) int {
	t.Helper()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	total := 0
	if err := conn.Raw(func(driver any) error {
		for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
			n, _, err := driver.(sqlite.DBStatus).Status(op, true)
			if err != nil {
				return err
			}
			total += n
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return total
}

func TestNavigationPageWork(t *testing.T) {
	t.Setenv("ARCHIVE_DATABASE_ROOT", "")
	p, _ := credentialPanel(t)
	<-p.refIndexDone
	measure := func(endpoint string, want int) int {
		t.Helper()
		navigationPages(t, p.db)
		w := request(t, p, "GET", "/api/"+endpoint, "localhost:8765", "", "")
		pages := navigationPages(t, p.db)
		var result struct {
			Items []json.RawMessage
			More  bool `json:"has_more"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Items) != want || !result.More {
			t.Fatalf("%s: wrong page, status %d, rows %d", endpoint, w.Code, len(result.Items))
		}
		return pages
	}
	previous := 0
	for _, n := range []int{128, 4096, 32768} {
		// Different timestamps, a fixed page size, and nonempty results at
		// every scale. Use the same insert triggers as the live archive.
		_, err := p.db.Exec(`WITH RECURSIVE seq(i) AS (VALUES(?1+1) UNION ALL SELECT i+1 FROM seq WHERE i<?2)
			INSERT INTO activity_events SELECT 's',i,'PushEvent','actor','o','r',datetime(1700000000+i,'unixepoch'),'{}' FROM seq;
			INSERT INTO ref_changes SELECT 'o','r','main','',event_id,'force_push' FROM activity_events WHERE rowid>?1 ORDER BY rowid;
			UPDATE ref_observations SET detected_at=datetime(1700000000+rowid,'unixepoch') WHERE rowid>?1`, previous, n)
		if err != nil {
			t.Fatal(err)
		}
		previous = n
		for _, endpoint := range []string{"events?summary=1", "refs?sort=newest", "refs?sort=oldest", "recent-ref-changes?sort=newest", "refs?sort=newest&kind=rewrites"} {
			pages := measure(endpoint+"&limit=20", 20)
			t.Logf("%d rows per table, %s: %d page fetches", n, endpoint, pages)
			// Allow B-tree growth and different page splits, but fail if the
			// handler starts scanning or sorting a large archive.
			if pages <= 0 || pages > 256 {
				t.Errorf("%s: unexpected page work %d", endpoint, pages)
			}
		}
	}
	// Skipping keys should remain much cheaper than joining and sorting
	// every skipped row. Page splits and page sizes vary by platform.
	deep := measure("refs?sort=newest&limit=20&offset=10000", 20)
	if deep <= 0 || deep > 512 {
		t.Fatalf("unexpected page work at offset 10000: %d", deep)
	}
	t.Logf("offset 10000: %d page fetches", deep)
	if _, err := p.db.Exec(`UPDATE ref_observations SET detected_at='2030-01-01' WHERE rowid<=1000`); err != nil {
		t.Fatal(err)
	}
	t.Logf("1000 tied timestamps: %d page fetches", measure("refs?sort=newest&limit=20", 20))
	checkRefPages(t, p)
}

// Compare the optimized page with the full ordering used by exports, both
// at a split timestamp and on a page containing complete ties.
func checkRefPages(t *testing.T, p *Server) {
	t.Helper()
	if _, err := p.db.Exec(`UPDATE ref_observations SET detected_at='2029-01-01' WHERE rowid BETWEEN 1001 AND 1004;
		DELETE FROM ref_observations WHERE rowid BETWEEN 2001 AND 2030`); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"sort=newest", "sort=oldest", "sort=newest&kind=rewrites",
		"sort=newest&kind=force_push&from=2023-01-01T00:00:00Z&before=2031-01-01T00:00:00Z",
		"sort=newest&ref=main", "sort=newest&name=r", "recent",
	} {
		q, err := refQuery(httptest.NewRequest("GET", "/api/refs?"+path, nil))
		if err != nil {
			t.Fatal(err)
		}
		if path == "recent" {
			q = recentRefQuery(nil, activityDates{direction: "DESC"})
		}
		for _, offset := range []int{256, 990, 1000, 1002, 10000, 32760, 33000} {
			got, err := p.readRefPage(t.Context(), q, 21, offset)
			if err != nil {
				t.Fatalf("%s offset %d: %v", path, offset, err)
			}
			var want []refRow
			err = eachRow(t.Context(), p.db, q.sql()+" LIMIT 21 OFFSET ?", append(q.args, offset), func(rows *sql.Rows) error {
				item, err := scanRef(rows)
				want = append(want, item)
				return err
			})
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("%s offset %d: page differs from export ordering (%v)", path, offset, err)
			}
		}
	}
}

func TestEventSummariesAndExactDetails(t *testing.T) {
	p, _ := credentialPanel(t)
	if _, err := p.db.Exec(`INSERT INTO activity_events VALUES
		('repo:a/b','1','WatchEvent','x','a','b','2026-01-01','{"payload":"first"}'),
		('user:x','1','WatchEvent','x','a','b','2026-01-01','{"payload":"second"}')`); err != nil {
		t.Fatal(err)
	}
	var page struct {
		Items []eventRow
		More  bool `json:"has_more"`
	}
	for _, tc := range []struct {
		q, scope, raw string
		more          bool
	}{
		{"summary=1&limit=1", "repo:a/b", "", true},
		{"summary=1&limit=1&offset=1", "user:x", "", false},
		{"summary=1&q=second", "user:x", "", false},
		{"scope=user%3Ax&event_id=1", "user:x", `{"payload":"second"}`, false},
	} {
		w := request(t, p, "GET", "/api/events?"+tc.q, "localhost:8765", "", "")
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.Items[0].Scope != tc.scope || page.Items[0].Raw != tc.raw || page.More != tc.more {
			t.Fatalf("wrong page %s: %s", tc.q, w.Body.String())
		}
	}
	w := request(t, p, "GET", "/api/export/events?summary=1&format=json", "localhost:8765", "", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "first") || !strings.Contains(w.Body.String(), "second") {
		t.Fatal("export lost event detail")
	}
}
