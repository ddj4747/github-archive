package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"githubarchive/internal/store"
)

// Commit counts use committer dates from retained Git objects. They show when
// a commit was made, not when it was pushed, and are bounded by now so that
// skewed future dates do not appear as recent work.
type statRange struct {
	span, bucket time.Duration
}

var statRanges = map[string]statRange{
	"24h": {24 * time.Hour, time.Hour},
	"7d":  {7 * 24 * time.Hour, 6 * time.Hour},
	"30d": {30 * 24 * time.Hour, 24 * time.Hour},
}

const statisticsTTL = 15 * time.Second

type statBucket struct {
	Start       string `json:"start"`
	Events      int    `json:"events"`
	Commits     int    `json:"commits"`
	RefChanges  int    `json:"ref_changes"`
	ForcePushes int    `json:"force_pushes"`
}
type statCount struct {
	Label string `json:"label"`
	Count int    `json:"count"`
}
type statRepository struct {
	Owner      string `json:"owner"`
	Name       string `json:"name"`
	Events     int    `json:"events"`
	Commits    int    `json:"commits"`
	RefChanges int    `json:"ref_changes"`
}
type statAuthor struct {
	Name    string `json:"name"`
	Email   string `json:"email"`
	Commits int    `json:"commits"`
}
type statPolling struct {
	Discovered int             `json:"discovered"`
	PolledHour int             `json:"polled_hour"`
	PolledDay  int             `json:"polled_day"`
	Never      int             `json:"never"`
	Oldest     string          `json:"oldest"`
	Schedule   *store.Schedule `json:"schedule"`
}
type statistics struct {
	GeneratedAt     string           `json:"generated_at"`
	Range           string           `json:"range"`
	BucketSeconds   int64            `json:"bucket_seconds"`
	Summary         map[string]int   `json:"summary"`
	Series          []statBucket     `json:"series"`
	EventTypes      []statCount      `json:"event_types"`
	TopRepositories []statRepository `json:"top_repositories"`
	TopActors       []statCount      `json:"top_actors"`
	TopAuthors      []statAuthor     `json:"top_authors"`
	Heatmap         [7][24]int       `json:"heatmap"`
	RecentRewrites  []refRow         `json:"recent_rewrites"`
	Polling         statPolling      `json:"polling"`
}

type statisticsCache struct {
	mu       sync.Mutex
	entries  map[string]statisticsEntry
	building map[string]chan struct{}
}
type statisticsEntry struct {
	at   time.Time
	body []byte
}

func (p *Server) statistics(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	name := r.URL.Query().Get("range")
	if name == "" {
		name = "24h"
	}
	rng, ok := statRanges[name]
	if !ok {
		http.Error(w, "unknown statistics range", http.StatusBadRequest)
		return
	}
	tz := 0
	if v := r.URL.Query().Get("tz"); v != "" {
		var err error
		if tz, err = strconv.Atoi(v); err != nil || tz < -840 || tz > 840 {
			http.Error(w, "invalid time zone offset", http.StatusBadRequest)
			return
		}
	}
	key := name + "/" + strconv.Itoa(tz)
	p.statCache.serve(w, r, key, statisticsTTL, "cannot compute statistics", func(now time.Time) (any, error) {
		return p.computeStatistics(r.Context(), name, rng, tz, now)
	})
}

// Share one computation per report and range. A canceled producer releases
// waiters to retry with their own contexts. Unrelated keys never wait on I/O.
func (cache *statisticsCache) serve(w http.ResponseWriter, r *http.Request, key string, ttl time.Duration, message string, build func(time.Time) (any, error)) {
	for {
		now := time.Now().UTC()
		cache.mu.Lock()
		if cached, ok := cache.entries[key]; ok && now.Sub(cached.at) < ttl {
			cache.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(cached.body)
			return
		}
		if pending := cache.building[key]; pending != nil {
			cache.mu.Unlock()
			select {
			case <-pending:
				continue
			case <-r.Context().Done():
				return
			}
		}
		if cache.building == nil {
			cache.building = make(map[string]chan struct{})
		}
		done := make(chan struct{})
		cache.building[key] = done
		cache.mu.Unlock()

		result, err := build(now)
		var body []byte
		if err == nil {
			body, err = json.Marshal(result)
		}
		cache.mu.Lock()
		if err == nil {
			if cache.entries == nil || len(cache.entries) >= 64 {
				cache.entries = make(map[string]statisticsEntry)
			}
			cache.entries[key] = statisticsEntry{at: now, body: body}
		}
		delete(cache.building, key)
		close(done)
		cache.mu.Unlock()
		if err != nil {
			http.Error(w, message, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
		return
	}
}

func sqlTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// eachRow runs a query and hands each row to scan, closing the result set.
func eachRow(ctx context.Context, db *sql.DB, q string, args []any, scan func(*sql.Rows) error) error {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (p *Server) computeStatistics(ctx context.Context, name string, rng statRange, tz int, now time.Time) (statistics, error) {
	offset := time.Duration(tz) * time.Minute
	// Buckets end at the next local boundary so days start at local midnight.
	end := now.Add(offset).Truncate(rng.bucket).Add(rng.bucket).Add(-offset)
	count := int(rng.span / rng.bucket)
	start := end.Add(-rng.span)
	out := statistics{GeneratedAt: now.Format(time.RFC3339), Range: name, BucketSeconds: int64(rng.bucket / time.Second), Summary: map[string]int{},
		Series: make([]statBucket, count), EventTypes: []statCount{}, TopRepositories: []statRepository{}, TopActors: []statCount{}, TopAuthors: []statAuthor{}, RecentRewrites: []refRow{}}
	for i := range out.Series {
		out.Series[i].Start = start.Add(time.Duration(i) * rng.bucket).Format(time.RFC3339)
	}
	from, until := sqlTime(start), sqlTime(now)
	bucketSec := int64(rng.bucket / time.Second)
	bucketOf := func(rows *sql.Rows, apply func(*statBucket, int, int)) error {
		var b, n, extra int
		if err := rows.Scan(&b, &n, &extra); err != nil {
			return err
		}
		if b >= 0 && b < count {
			apply(&out.Series[b], n, extra)
		}
		return nil
	}
	const eventWindow = ` FROM activity_events WHERE julianday(at)>=julianday(?1) AND julianday(at)<=julianday(?2)`
	const commitWindow = ` FROM commit_user_evidence WHERE role='committer' AND julianday(at)>=julianday(?1) AND julianday(at)<=julianday(?2)`
	// The first mirror of a repository records every existing branch and tag as
	// created; those are excluded so statistics show changes, not initial syncs.
	const refWindow = ` FROM ref_timeline t INDEXED BY ref_time CROSS JOIN ref_changes c ON c.rowid=t.change_id
		WHERE t.source='observation' AND julianday(t.at)>=julianday(?1) AND julianday(t.at)<=julianday(?2) AND
		CASE WHEN t.kind='create' THEN julianday(t.at)-julianday((
			SELECT min(f.detected_at) FROM ref_observations f WHERE f.owner=c.owner AND f.name=c.name
		))>=2.0/1440 ELSE 1 END`
	window := []any{from, until, bucketSec}
	queries := []struct {
		q     string
		apply func(*statBucket, int, int)
	}{
		{`SELECT CAST((julianday(at)-julianday(?1))*86400/?3 AS INTEGER) AS b,count(DISTINCT event_id),0` + eventWindow + ` GROUP BY b`,
			func(s *statBucket, n, _ int) { s.Events = n }},
		{`SELECT CAST((julianday(at)-julianday(?1))*86400/?3 AS INTEGER) AS b,count(DISTINCT sha),0` + commitWindow + ` GROUP BY b`,
			func(s *statBucket, n, _ int) { s.Commits = n }},
		{`SELECT CAST((julianday(t.at)-julianday(?1))*86400/?3 AS INTEGER) AS b,count(*),sum(t.kind='force_push')` + refWindow + ` GROUP BY b`,
			func(s *statBucket, n, forced int) { s.RefChanges, s.ForcePushes = n, forced }},
	}
	for _, query := range queries {
		if err := eachRow(ctx, p.reports, query.q, window, func(rows *sql.Rows) error { return bucketOf(rows, query.apply) }); err != nil {
			return out, err
		}
	}

	hour, day := sqlTime(now.Add(-time.Hour)), sqlTime(now.Add(-24*time.Hour))
	var commitsHour, commitsDay, eventsHour, eventsDay, pushesHour, refsHour, refsDay, forced, deleted, people int
	for _, q := range []struct {
		sql  string
		args []any
		dest []any
	}{
		{`SELECT count(DISTINCT CASE WHEN julianday(at)>=julianday(?3) THEN sha END),count(DISTINCT sha)` + commitWindow, []any{day, until, hour}, []any{&commitsHour, &commitsDay}},
		{`SELECT count(DISTINCT CASE WHEN julianday(at)>=julianday(?3) THEN event_id END),count(DISTINCT event_id),
			count(DISTINCT CASE WHEN julianday(at)>=julianday(?3) AND event_type='PushEvent' THEN event_id END)` + eventWindow, []any{day, until, hour}, []any{&eventsHour, &eventsDay, &pushesHour}},
		{`SELECT COALESCE(sum(julianday(t.at)>=julianday(?3)),0),count(*)` + refWindow, []any{day, until, hour}, []any{&refsHour, &refsDay}},
		{`SELECT COALESCE(sum(t.kind='force_push'),0),COALESCE(sum(t.kind='delete'),0)` + refWindow, []any{from, until}, []any{&forced, &deleted}},
		{`SELECT count(DISTINCT lower(login))` + eventWindow + ` AND login<>''`, []any{from, until}, []any{&people}},
	} {
		if err := p.reports.QueryRowContext(ctx, q.sql, q.args...).Scan(q.dest...); err != nil {
			return out, err
		}
	}

	if err := eachRow(ctx, p.reports, `SELECT event_type,count(DISTINCT event_id) AS n`+eventWindow+` GROUP BY event_type ORDER BY n DESC,event_type LIMIT 12`, []any{from, until}, func(rows *sql.Rows) error {
		var c statCount
		err := rows.Scan(&c.Label, &c.Count)
		out.EventTypes = append(out.EventTypes, c)
		return err
	}); err != nil {
		return out, err
	}
	if err := eachRow(ctx, p.reports, `SELECT min(login),count(DISTINCT event_id) AS n`+eventWindow+` AND login<>'' GROUP BY lower(login) ORDER BY n DESC,lower(login) LIMIT 10`, []any{from, until}, func(rows *sql.Rows) error {
		var c statCount
		err := rows.Scan(&c.Label, &c.Count)
		out.TopActors = append(out.TopActors, c)
		return err
	}); err != nil {
		return out, err
	}
	if err := eachRow(ctx, p.reports, `SELECT min(a.person),a.email,count(DISTINCT a.sha) AS n FROM commit_user_evidence k
		CROSS JOIN commit_user_evidence a ON a.owner=k.owner AND a.name=k.name AND a.sha=k.sha AND a.role='author'
		WHERE k.role='committer' AND julianday(k.at)>=julianday(?1) AND julianday(k.at)<=julianday(?2)
		GROUP BY a.email ORDER BY n DESC,a.email LIMIT 10`, []any{from, until}, func(rows *sql.Rows) error {
		var a statAuthor
		err := rows.Scan(&a.Name, &a.Email, &a.Commits)
		out.TopAuthors = append(out.TopAuthors, a)
		return err
	}); err != nil {
		return out, err
	}

	repos := map[string]*statRepository{}
	repo := func(owner, name string) *statRepository {
		key := strings.ToLower(owner + "/" + name)
		if repos[key] == nil {
			repos[key] = &statRepository{Owner: owner, Name: name}
		}
		return repos[key]
	}
	for _, q := range []struct {
		sql   string
		apply func(*statRepository, int)
	}{
		{`SELECT min(repo_owner),min(repo_name),count(DISTINCT event_id)` + eventWindow + ` AND repo_owner<>'' AND repo_name<>'' GROUP BY lower(repo_owner),lower(repo_name)`, func(r *statRepository, n int) { r.Events = n }},
		{`SELECT min(owner),min(name),count(DISTINCT sha)` + commitWindow + ` GROUP BY lower(owner),lower(name)`, func(r *statRepository, n int) { r.Commits = n }},
		{`SELECT min(c.owner),min(c.name),count(*)` + refWindow + ` GROUP BY lower(c.owner),lower(c.name)`, func(r *statRepository, n int) { r.RefChanges = n }},
	} {
		if err := eachRow(ctx, p.reports, q.sql, []any{from, until}, func(rows *sql.Rows) error {
			var owner, name string
			var n int
			if err := rows.Scan(&owner, &name, &n); err != nil {
				return err
			}
			q.apply(repo(owner, name), n)
			return nil
		}); err != nil {
			return out, err
		}
	}
	for _, r := range repos {
		out.TopRepositories = append(out.TopRepositories, *r)
	}
	sort.Slice(out.TopRepositories, func(i, j int) bool {
		a, b := out.TopRepositories[i], out.TopRepositories[j]
		if x, y := a.Events+a.Commits+a.RefChanges, b.Events+b.Commits+b.RefChanges; x != y {
			return x > y
		}
		return strings.ToLower(a.Owner+"/"+a.Name) < strings.ToLower(b.Owner+"/"+b.Name)
	})
	out.TopRepositories = out.TopRepositories[:min(10, len(out.TopRepositories))]

	shift := strconv.Itoa(tz) + " minutes"
	if tz >= 0 {
		shift = "+" + shift
	}
	if err := eachRow(ctx, p.reports, `SELECT CAST(strftime('%w',at,?3) AS INTEGER),CAST(strftime('%H',at,?3) AS INTEGER),count(DISTINCT sha)`+commitWindow+` GROUP BY 1,2`, []any{from, until, shift}, func(rows *sql.Rows) error {
		var weekday, hour, n int
		if err := rows.Scan(&weekday, &hour, &n); err != nil {
			return err
		}
		if weekday >= 0 && weekday < 7 && hour >= 0 && hour < 24 {
			out.Heatmap[weekday][hour] = n
		}
		return nil
	}); err != nil {
		return out, err
	}

	if err := eachRow(ctx, p.reports, timelineSelect("ref_rewrite_time")+` WHERE t.kind IN ('force_push','delete') ORDER BY julianday(`+refClock+`) DESC NULLS LAST,`+refTieOrder+` LIMIT 10`, nil, func(rows *sql.Rows) error {
		ref, err := scanRef(rows)
		out.RecentRewrites = append(out.RecentRewrites, ref)
		return err
	}); err != nil {
		return out, err
	}

	var oldest sql.NullString
	if err := p.reports.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(last_polled=''),0),
		COALESCE(sum(last_polled<>'' AND julianday(last_polled)>=julianday(?1)),0),
		COALESCE(sum(last_polled<>'' AND julianday(last_polled)>=julianday(?2)),0),
		min(CASE WHEN last_polled<>'' THEN last_polled END) FROM discovered_repositories`, hour, day).
		Scan(&out.Polling.Discovered, &out.Polling.Never, &out.Polling.PolledHour, &out.Polling.PolledDay, &oldest); err != nil {
		return out, err
	}
	out.Polling.Oldest = oldest.String
	var raw string
	if err := p.reports.QueryRowContext(ctx, `SELECT cursor FROM poll_cursors WHERE feed=?`, store.ScheduleFeed).Scan(&raw); err == nil {
		var plan store.Schedule
		if json.Unmarshal([]byte(raw), &plan) == nil {
			out.Polling.Schedule = &plan
		}
	} else if err != sql.ErrNoRows {
		return out, err
	}

	out.Summary = map[string]int{
		"commits_hour": commitsHour, "commits_day": commitsDay, "events_hour": eventsHour, "events_day": eventsDay,
		"pushes_hour": pushesHour, "ref_changes_hour": refsHour, "ref_changes_day": refsDay,
		"force_pushes": forced, "deletions": deleted, "active_people": people, "active_repositories": len(repos),
	}
	return out, nil
}
