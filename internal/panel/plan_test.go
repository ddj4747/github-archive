package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTimelinePlans(t *testing.T) {
	p, _ := credentialPanel(t)
	for _, path := range []string{
		"recent", "?sort=newest", "?sort=oldest", "?sort=newest&kind=rewrites",
		"?sort=newest&owner=a&name=b", "?sort=newest&from=2020-01-01T00:00:00Z",
		"?sort=newest&kind=delete", "?sort=newest&kind=force_push", "?sort=newest&ref=topic",
		"?owner=a&name=b&kind=rewrites", "?sort=oldest&from=2020-01-01T00:00:00Z&include_undated=1",
	} {
		q, a, err := refQuery(httptest.NewRequest("GET", "/api/refs"+path, nil))
		if err != nil {
			t.Fatal(err)
		}
		if path == "recent" {
			q, a = recentRefQuery(nil, activityDates{direction: "DESC"})
		}
		rows, err := p.db.Query("EXPLAIN QUERY PLAN "+q+" LIMIT 21 OFFSET 0", a...)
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

func TestPageReadsStayIndependent(t *testing.T) {
	p, _ := credentialPanel(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, db := range []*sql.DB{p.reports, p.exports, p.searchDB} {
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
