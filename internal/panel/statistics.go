package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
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

type rowQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// eachRow runs a query and hands each row to scan, closing the result set.
func eachRow(ctx context.Context, db rowQuerier, q string, args []any, scan func(*sql.Rows) error) error {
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
	w := reportWindow{
		from: sqlTime(start), until: sqlTime(now), hour: sqlTime(now.Add(-time.Hour)),
		day: sqlTime(now.Add(-24 * time.Hour)), bucket: out.BucketSeconds, shift: strconv.Itoa(tz) + " minutes",
	}
	if tz >= 0 {
		w.shift = "+" + w.shift
	}

	// Each source owns disjoint fields in out and its own read snapshot.
	// Keep distinct counts in SQLite so large windows can spill to disk.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var events, commits, refs reportPart
	var wg sync.WaitGroup
	for i, part := range []struct {
		result *reportPart
		read   func(context.Context, *sql.Tx, *statistics, *reportPart) error
	}{{&events, w.events}, {&commits, w.commits}, {&refs, w.refsAndHeatmap}} {
		wg.Go(func() {
			tx, err := p.reports[i].BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err == nil {
				defer tx.Rollback()
				err = part.read(ctx, tx, &out, part.result)
			}
			if err != nil {
				part.result.err = err
				cancel()
			}
		})
	}
	wg.Wait()
	if err := errors.Join(events.err, commits.err, refs.err); err != nil {
		return out, err
	}
	out.Summary = map[string]int{
		"commits_hour": commits.hour, "commits_day": commits.day, "events_hour": events.hour, "events_day": events.day,
		"pushes_hour": events.pushes, "ref_changes_hour": refs.hour, "ref_changes_day": refs.day,
		"force_pushes": refs.forced, "deletions": refs.deleted, "active_people": events.people,
	}
	out.rankRepositories(events.repos, commits.repos, refs.repos)
	return out, nil
}

type reportWindow struct {
	from, until, hour, day, shift string
	bucket                        int64
}

type reportPart struct {
	hour, day, pushes, forced, deleted, people int
	repos                                      []statRepository
	err                                        error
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

func (w reportWindow) events(ctx context.Context, tx *sql.Tx, out *statistics, part *reportPart) error {
	if err := tx.QueryRowContext(ctx, `SELECT count(DISTINCT event_id) FILTER (WHERE julianday(at)>=julianday(?3)),count(DISTINCT event_id),
		count(DISTINCT event_id) FILTER (WHERE julianday(at)>=julianday(?3) AND event_type='PushEvent')`+eventWindow,
		w.day, w.until, w.hour).Scan(&part.hour, &part.day, &part.pushes); err != nil {
		return err
	}
	if err := eachRow(ctx, tx, `SELECT CAST((julianday(at)-julianday(?1))*86400/?3 AS INTEGER) AS b,count(DISTINCT event_id)`+eventWindow+` GROUP BY b`, []any{w.from, w.until, w.bucket}, func(rows *sql.Rows) error {
		var b, n int
		if err := rows.Scan(&b, &n); err != nil {
			return err
		}
		if b >= 0 && b < len(out.Series) {
			out.Series[b].Events = n
		}
		return nil
	}); err != nil {
		return err
	}
	if err := eachRow(ctx, tx, `SELECT event_type,count(DISTINCT event_id) AS n`+eventWindow+` GROUP BY event_type ORDER BY n DESC,event_type LIMIT 12`, []any{w.from, w.until}, func(rows *sql.Rows) error {
		var c statCount
		err := rows.Scan(&c.Label, &c.Count)
		out.EventTypes = append(out.EventTypes, c)
		return err
	}); err != nil {
		return err
	}
	if err := eachRow(ctx, tx, `SELECT min(login),count(DISTINCT event_id) AS n,count(*) OVER ()`+eventWindow+` AND login<>'' GROUP BY lower(login) ORDER BY n DESC,lower(login) LIMIT 10`, []any{w.from, w.until}, func(rows *sql.Rows) error {
		var c statCount
		err := rows.Scan(&c.Label, &c.Count, &part.people)
		out.TopActors = append(out.TopActors, c)
		return err
	}); err != nil {
		return err
	}

	return eachRow(ctx, tx, `SELECT min(repo_owner),min(repo_name),count(DISTINCT event_id)`+eventWindow+` AND repo_owner<>'' AND repo_name<>'' GROUP BY lower(repo_owner),lower(repo_name)`, []any{w.from, w.until}, func(rows *sql.Rows) error {
		var r statRepository
		err := rows.Scan(&r.Owner, &r.Name, &r.Events)
		part.repos = append(part.repos, r)
		return err
	})
}

func (w reportWindow) commits(ctx context.Context, tx *sql.Tx, out *statistics, part *reportPart) error {
	if err := tx.QueryRowContext(ctx, `SELECT count(DISTINCT sha) FILTER (WHERE julianday(at)>=julianday(?3)),count(DISTINCT sha)`+commitWindow,
		w.day, w.until, w.hour).Scan(&part.hour, &part.day); err != nil {
		return err
	}
	if err := eachRow(ctx, tx, `SELECT CAST((julianday(at)-julianday(?1))*86400/?3 AS INTEGER) AS b,count(DISTINCT sha)`+commitWindow+` GROUP BY b`, []any{w.from, w.until, w.bucket}, func(rows *sql.Rows) error {
		var b, n int
		if err := rows.Scan(&b, &n); err != nil {
			return err
		}
		if b >= 0 && b < len(out.Series) {
			out.Series[b].Commits = n
		}
		return nil
	}); err != nil {
		return err
	}
	if err := eachRow(ctx, tx, `SELECT min(a.person),a.email,count(DISTINCT a.sha) AS n FROM panel_author_time k
		CROSS JOIN commit_user_evidence a ON a.rowid=k.author_id
		WHERE k.committed BETWEEN julianday(?1) AND julianday(?2)
		GROUP BY a.email ORDER BY n DESC,a.email LIMIT 10`, []any{w.from, w.until}, func(rows *sql.Rows) error {
		var a statAuthor
		err := rows.Scan(&a.Name, &a.Email, &a.Commits)
		out.TopAuthors = append(out.TopAuthors, a)
		return err
	}); err != nil {
		return err
	}
	return eachRow(ctx, tx, `SELECT min(owner),min(name),count(DISTINCT sha)`+commitWindow+` GROUP BY lower(owner),lower(name)`, []any{w.from, w.until}, func(rows *sql.Rows) error {
		var r statRepository
		err := rows.Scan(&r.Owner, &r.Name, &r.Commits)
		part.repos = append(part.repos, r)
		return err
	})
}

// Run the heatmap alongside ref reporting to balance the three readers.
// All four reports use the same time bounds, including the timezone offset.
func (w reportWindow) refsAndHeatmap(ctx context.Context, tx *sql.Tx, out *statistics, part *reportPart) error {
	if err := w.refs(ctx, tx, out, part); err != nil {
		return err
	}
	return eachRow(ctx, tx, `SELECT CAST(strftime('%w%H',julianday(at),?3) AS INTEGER),count(DISTINCT sha)`+commitWindow+` GROUP BY 1`, []any{w.from, w.until, w.shift}, func(rows *sql.Rows) error {
		var slot, n int
		if err := rows.Scan(&slot, &n); err != nil {
			return err
		}
		weekday, hour := slot/100, slot%100
		if weekday >= 0 && weekday < 7 && hour >= 0 && hour < 24 {
			out.Heatmap[weekday][hour] = n
		}
		return nil
	})
}

func (w reportWindow) refs(ctx context.Context, tx *sql.Tx, out *statistics, part *reportPart) error {
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE julianday(t.at)>=julianday(?3)),count(*)`+refWindow,
		w.day, w.until, w.hour).Scan(&part.hour, &part.day); err != nil {
		return err
	}
	if err := eachRow(ctx, tx, `SELECT CAST((julianday(t.at)-julianday(?1))*86400/?3 AS INTEGER) AS b,count(*),sum(t.kind='force_push'),sum(t.kind='delete')`+refWindow+` GROUP BY b`, []any{w.from, w.until, w.bucket}, func(rows *sql.Rows) error {
		var b, n, forced, deleted int
		if err := rows.Scan(&b, &n, &forced, &deleted); err != nil {
			return err
		}
		part.forced += forced
		part.deleted += deleted
		if b >= 0 && b < len(out.Series) {
			out.Series[b].RefChanges, out.Series[b].ForcePushes = n, forced
		}
		return nil
	}); err != nil {
		return err
	}
	if err := eachRow(ctx, tx, timelineSelect("ref_rewrite_time")+` WHERE t.kind IN ('force_push','delete') ORDER BY julianday(`+refClock+`) DESC NULLS LAST,`+refTieOrder+` LIMIT 10`, nil, func(rows *sql.Rows) error {
		ref, err := scanRef(rows)
		out.RecentRewrites = append(out.RecentRewrites, ref)
		return err
	}); err != nil {
		return err
	}

	var oldest sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(last_polled=''),0),
		COALESCE(sum(last_polled<>'' AND julianday(last_polled)>=julianday(?1)),0),
		COALESCE(sum(last_polled<>'' AND julianday(last_polled)>=julianday(?2)),0),
		min(CASE WHEN last_polled<>'' THEN last_polled END) FROM discovered_repositories`, w.hour, w.day).
		Scan(&out.Polling.Discovered, &out.Polling.Never, &out.Polling.PolledHour, &out.Polling.PolledDay, &oldest); err != nil {
		return err
	}
	out.Polling.Oldest = oldest.String
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT cursor FROM poll_cursors WHERE feed=?`, store.ScheduleFeed).Scan(&raw); err == nil {
		var plan store.Schedule
		if json.Unmarshal([]byte(raw), &plan) == nil {
			out.Polling.Schedule = &plan
		}
	} else if err != sql.ErrNoRows {
		return err
	}

	return eachRow(ctx, tx, `SELECT min(c.owner),min(c.name),count(*)`+refWindow+` GROUP BY lower(c.owner),lower(c.name)`, []any{w.from, w.until}, func(rows *sql.Rows) error {
		var r statRepository
		err := rows.Scan(&r.Owner, &r.Name, &r.RefChanges)
		part.repos = append(part.repos, r)
		return err
	})
}

// Merge in source order to preserve the original display casing. Maintain
// only ten ranked keys, without sorting or lowercasing the entire map again.
func (s *statistics) rankRepositories(groups ...[]statRepository) {
	repos := make(map[string]statRepository)
	for _, group := range groups {
		for _, r := range group {
			key := strings.ToLower(r.Owner + "/" + r.Name)
			if prev, ok := repos[key]; ok {
				r.Owner, r.Name = prev.Owner, prev.Name
				r.Events += prev.Events
				r.Commits += prev.Commits
				r.RefChanges += prev.RefChanges
			}
			repos[key] = r
		}
	}
	s.Summary["active_repositories"] = len(repos)
	type ranked struct {
		key   string
		total int
	}
	top := make([]ranked, 0, 10)
	for key, r := range repos {
		total := r.Events + r.Commits + r.RefChanges
		i := len(top)
		for i > 0 && (total > top[i-1].total || total == top[i-1].total && key < top[i-1].key) {
			i--
		}
		if i < cap(top) {
			top = top[:min(len(top)+1, cap(top))]
			copy(top[i+1:], top[i:])
			top[i] = ranked{key, total}
		}
	}
	for _, r := range top {
		s.TopRepositories = append(s.TopRepositories, repos[r.key])
	}
}
