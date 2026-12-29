package panel

import (
	"fmt"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Run explicitly with -bench=BenchmarkLargePanel -benchtime=5x. Keep setup
// outside the timings. Use the same fixture and handlers on both revisions.
func BenchmarkLargePanel(b *testing.B) {
	b.Setenv("ARCHIVE_DATABASE_ROOT", "")
	root := b.TempDir()
	path := filepath.Join(root, "config.yaml")
	var config strings.Builder
	fmt.Fprintf(&config, "data_root: '%s'\nrepositories:\n", filepath.ToSlash(root))
	for i := 1; i <= 32; i++ {
		fmt.Fprintf(&config, "  - {owner: org%d, name: repo%d}\n", i%100, i)
	}
	if err := os.WriteFile(path, []byte(config.String()), 0600); err != nil {
		b.Fatal(err)
	}
	seedPanelBenchmark(b, path)
	for _, name := range []string{"archive.sqlite", "credentials.sqlite"} {
		info, err := os.Stat(filepath.Join(root, name))
		if err != nil {
			b.Fatal(err)
		}
		b.Logf("%s %.1f MiB", name, float64(info.Size())/(1<<20))
	}
	runPanelBenchmark(b, path)
}

func seedPanelBenchmark(b *testing.B, path string) {
	p, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer p.Close()
	<-p.refIndexDone
	const sequence = `WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<800000)
			INSERT INTO fixture SELECT i,'org'||(i%100),'repo'||(i%10000),printf('%040x',i),
			'user'||(i%5001),strftime('%Y-%m-%dT%H:%M:%fZ','now',printf('-%d seconds', (800000-i)*48)) FROM seq`
	for _, q := range []string{
		`PRAGMA cache_size=-131072`,
		`CREATE TEMP TABLE fixture(i,owner,name,sha,login,at)`, sequence,
		`INSERT INTO discovered_repositories SELECT owner,name,owner,at FROM fixture WHERE i<=8000`,
		`INSERT INTO activity_events SELECT 'repo:'||owner||'/'||name,i,CASE WHEN i%5=0 THEN 'PushEvent' ELSE 'WatchEvent' END,login,owner,name,at,
			json_object('payload',json_object('ref','refs/heads/main','head',sha,'before',printf('%040x',i-10000),'text',printf('%01600d',i))) FROM fixture WHERE i>400000`,
		`INSERT INTO ref_changes SELECT owner,name,'refs/heads/main',printf('%040x',i-10000),sha,
			CASE WHEN i%101=0 THEN 'force_push' ELSE 'update' END FROM fixture WHERE i>400000`,
		`UPDATE ref_observations SET detected_at=strftime('%Y-%m-%dT%H:%M:%fZ','now',printf('-%d seconds',(400000-rowid)*48))`,
		`INSERT INTO commit_user_commits SELECT owner,name,sha,'Synthetic commit '||i FROM fixture`,
		`INSERT INTO commit_user_evidence SELECT owner,name,sha,role,login,login||'@example.test',at,'git','','Synthetic commit '||i FROM fixture CROSS JOIN (SELECT 'author' AS role UNION ALL SELECT 'committer')`,
		`INSERT INTO commit_user_push_links SELECT owner,name,i,login,sha,at FROM fixture WHERE i>400000 AND i%5=0`,
		`DROP TABLE fixture`,
	} {
		if _, err := p.db.Exec(q); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := p.credentialDB.Exec(`WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<800000)
			INSERT INTO credential_commits SELECT 'org'||(i%100),'repo'||(i%10000),printf('%040x',i) FROM seq;
			INSERT INTO credential_commit_epochs SELECT rowid,0 FROM credential_commits`); err != nil {
		b.Fatal(err)
	}
}

func runPanelBenchmark(b *testing.B, path string) {
	start := time.Now()
	p, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer p.Close()
	<-p.refIndexDone
	b.Logf("reopen including tip check %v", time.Since(start))
	start = time.Now()
	p.startIdentityIndex()
	<-p.identityReady
	b.Logf("commit-user search index %v", time.Since(start))
	start = time.Now()
	p.startActivityIndex()
	for i, span := range activityStages {
		coverage := int64(math.MinInt64)
		if span > 0 {
			coverage = start.Add(time.Minute - span).UnixMilli()
		}
		for p.activity.coverage.Load() > coverage {
			time.Sleep(time.Millisecond)
		}
		b.Logf("statistics index stage %d of %d %v", i+1, len(activityStages), time.Since(start))
	}
	b.Run("overview", func(b *testing.B) {
		for b.Loop() {
			for _, endpoint := range []string{"stats", "events?summary=1&limit=6", "targets?limit=6"} {
				benchmarkRequest(b, p, endpoint)
			}
		}
	})
	for _, endpoint := range []string{
		"stats", "targets?limit=6", "targets?status=archived&limit=5",
		"events?limit=20", "events?summary=1&limit=20", "events?type=PushEvent&limit=20", "filter-options",
		"recent-ref-changes?limit=6", "refs?sort=newest&limit=20", "refs?sort=oldest&limit=20",
		"refs?sort=newest&kind=rewrites&limit=20", "commit-users?limit=20", "workers",
		"statistics?range=24h", "statistics?range=30d", "statistics?range=1y", "statistics?range=1y&repository=org7", "activity-calendar", "credentials?grouped=1&limit=20",
		"refs?sort=newest&limit=20&offset=10000",
		"commit-users?limit=20&q=user42", "commit-users?limit=20&q=*@example.test",
	} {
		b.Run(endpoint, func(b *testing.B) {
			for b.Loop() {
				p.statCache.entries = nil // measure actual work, excluding TTL hits
				benchmarkRequest(b, p, endpoint)
			}
		})
	}
}

func benchmarkRequest(b *testing.B, p *Server, endpoint string) {
	r := httptest.NewRequest("GET", "http://localhost/api/"+endpoint, nil)
	r.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	if w.Code != 200 {
		b.Fatalf("%d: %s", w.Code, w.Body.String())
	}
}
