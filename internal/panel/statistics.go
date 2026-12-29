package panel

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"githubarchive/internal/model"
	"githubarchive/internal/store"
)

// Commit counts use committer dates from retained Git objects. They show when
// a commit was made, not when it was pushed, and are bounded by now so that
// skewed future dates do not appear as recent work.
type statRange struct {
	span, bucket time.Duration
}

const day = 24 * time.Hour

var statRanges = map[string]statRange{
	"24h": {day, time.Hour},
	"7d":  {7 * day, 6 * time.Hour},
	"30d": {30 * day, day},
	"90d": {90 * day, day},
	"1y":  {53 * 7 * day, 7 * day},
}

const statisticsTTL = 15 * time.Second
const maxCustomDays = 3660

// A statPeriod starts and ends on local bucket boundaries. The period before
// it has the same length, and is compared up to the same elapsed time.
type statPeriod struct {
	name       string
	start, end time.Time
	bucket     time.Duration
}

func (s statRange) period(name string, tz int, now time.Time) statPeriod {
	offset := time.Duration(tz) * time.Minute
	// Buckets end at the next local boundary so days start at local midnight.
	end := now.Add(offset).Truncate(s.bucket).Add(s.bucket).Add(-offset)
	return statPeriod{name, end.Add(-s.span), end, s.bucket}
}

// customPeriod covers whole local days, including both named dates.
func customPeriod(from, to string, tz int, now time.Time) (statPeriod, error) {
	first, err := time.Parse(time.DateOnly, from)
	last, err2 := time.Parse(time.DateOnly, to)
	if err = errors.Join(err, err2); err != nil {
		return statPeriod{}, err
	}
	offset := time.Duration(tz) * time.Minute
	start, end := first.Add(-offset), last.Add(day-offset)
	if !end.After(start) || end.Sub(start) > maxCustomDays*day || first.Year() < 1970 || start.After(now) {
		return statPeriod{}, errors.New("invalid period")
	}
	bucket := 30 * day
	for _, step := range []struct{ days, bucket time.Duration }{{2, time.Hour}, {14, 6 * time.Hour}, {120, day}, {1100, 7 * day}} {
		if end.Sub(start) <= step.days*day {
			bucket = step.bucket
			break
		}
	}
	return statPeriod{"custom", start, end, bucket}, nil
}

func (s statPeriod) before() time.Time { return s.start.Add(-s.end.Sub(s.start)) }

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
	From            string           `json:"from"`
	Until           string           `json:"until"`
	Repository      string           `json:"repository"`
	BucketSeconds   int64            `json:"bucket_seconds"`
	Summary         map[string]int   `json:"summary"`
	Totals          statTotals       `json:"totals"`
	Previous        statTotals       `json:"previous"`
	NewAuthors      *int             `json:"new_authors"`
	Series          []statBucket     `json:"series"`
	PreviousSeries  []statBucket     `json:"previous_series"`
	EventTypes      []statCount      `json:"event_types"`
	RefKinds        []statCount      `json:"ref_kinds"`
	EmailDomains    []statCount      `json:"email_domains"`
	TopRepositories []statRepository `json:"top_repositories"`
	TopActors       []statCount      `json:"top_actors"`
	TopAuthors      []statAuthor     `json:"top_authors"`
	Heatmap         [7][24]int       `json:"heatmap"`
	RecentRewrites  []refRow         `json:"recent_rewrites"`
	Polling         statPolling      `json:"polling"`
}

// statTotals describes one whole period, unlike the hour and day counts in
// the summary, which always end now.
type statTotals struct {
	Commits      int `json:"commits"`
	Events       int `json:"events"`
	Pushes       int `json:"pushes"`
	RefChanges   int `json:"ref_changes"`
	ForcePushes  int `json:"force_pushes"`
	Deletions    int `json:"deletions"`
	People       int `json:"people"`
	Authors      int `json:"authors"`
	Repositories int `json:"repositories"`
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

// timeZone reads the browser's offset from UTC in minutes.
func timeZone(r *http.Request) (int, error) {
	v := r.URL.Query().Get("tz")
	if v == "" {
		return 0, nil
	}
	tz, err := strconv.Atoi(v)
	if err != nil || tz < -840 || tz > 840 {
		return 0, errors.New("invalid time zone offset")
	}
	return tz, nil
}

// repositoryFilter accepts an owner or an owner/repository pair.
func repositoryFilter(r *http.Request) (string, error) {
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("repository")))
	if v == "" {
		return "", nil
	}
	owner, name, pair := strings.Cut(v, "/")
	if !model.ValidSegment(owner) || pair && !model.ValidSegment(name) {
		return "", errors.New("invalid repository filter")
	}
	return v, nil
}

func (p *Server) statistics(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	query, now := r.URL.Query(), time.Now().UTC()
	tz, err := timeZone(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	repository, err := repositoryFilter(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	name := query.Get("range")
	period := func(now time.Time) (statPeriod, error) {
		return customPeriod(query.Get("from"), query.Get("to"), tz, now)
	}
	if name != "custom" {
		if name == "" {
			name = "24h"
		}
		rng, ok := statRanges[name]
		if !ok {
			http.Error(w, "unknown statistics range", http.StatusBadRequest)
			return
		}
		period = func(now time.Time) (statPeriod, error) { return rng.period(name, tz, now), nil }
	}
	wanted, err := period(now)
	if err != nil {
		http.Error(w, "invalid statistics period", http.StatusBadRequest)
		return
	}
	if !p.activitySince(w, r, min(wanted.before().UnixMilli(), now.Add(-day).UnixMilli())) {
		return
	}
	key := strings.Join([]string{name, query.Get("from"), query.Get("to"), strconv.Itoa(tz), repository}, "|")
	p.statCache.serve(w, r, key, statisticsTTL, "cannot compute statistics", func(now time.Time) (any, error) {
		period, err := period(now)
		if err != nil {
			return nil, err
		}
		if err := p.activity.update(r.Context(), p.reports[2]); err != nil {
			return nil, err
		}
		return p.computeStatistics(r.Context(), period, tz, repository, now)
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

func (p *Server) computeStatistics(ctx context.Context, period statPeriod, tz int, repository string, now time.Time) (statistics, error) {
	out := p.activity.summarize(period, tz, repository, now)
	tx, err := p.reports[2].BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	where, args := "", []any{sqlTime(period.start), sqlTime(period.last(now))}
	if owner, name, pair := strings.Cut(repository, "/"); repository != "" {
		where, args = " AND c.owner=? COLLATE NOCASE", append(args, owner)
		if pair {
			where, args = where+" AND c.name=? COLLATE NOCASE", append(args, name)
		}
	}
	if err := eachRow(ctx, tx, timelineSelect("ref_rewrite_time")+` WHERE t.kind IN ('force_push','delete') AND julianday(t.at)>=julianday(?) AND julianday(t.at)<=julianday(?)`+where+
		` ORDER BY julianday(`+refClock+`) DESC,`+refTieOrder+` LIMIT 10`, args, func(rows *sql.Rows) error {
		ref, err := scanRef(rows)
		out.RecentRewrites = append(out.RecentRewrites, ref)
		return err
	}); err != nil {
		return out, err
	}
	out.Polling, err = readPolling(ctx, tx, now)
	return out, err
}

func readPolling(ctx context.Context, tx *sql.Tx, now time.Time) (statPolling, error) {
	var out statPolling
	var oldest sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(last_polled=''),0),
		COALESCE(sum(last_polled<>'' AND julianday(last_polled)>=julianday(?1)),0),
		COALESCE(sum(last_polled<>'' AND julianday(last_polled)>=julianday(?2)),0),
		min(CASE WHEN last_polled<>'' THEN last_polled END) FROM discovered_repositories`, sqlTime(now.Add(-time.Hour)), sqlTime(now.Add(-day))).
		Scan(&out.Discovered, &out.Never, &out.PolledHour, &out.PolledDay, &oldest); err != nil {
		return out, err
	}
	out.Oldest = oldest.String
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT cursor FROM poll_cursors WHERE feed=?`, store.ScheduleFeed).Scan(&raw); err == nil {
		var plan store.Schedule
		if json.Unmarshal([]byte(raw), &plan) == nil {
			out.Schedule = &plan
		}
	} else if err != sql.ErrNoRows {
		return out, err
	}
	return out, nil
}

// last is the final instant of a period that has happened already.
func (s statPeriod) last(now time.Time) time.Time {
	if end := s.end.Add(-time.Millisecond); end.Before(now) {
		return end
	}
	return now
}

// selected marks the repositories a filter covers. Nil means all of them.
func (x *activityIndex) selected(repository string) func(uint32) bool {
	if repository == "" {
		return func(uint32) bool { return true }
	}
	if strings.Contains(repository, "/") {
		id, ok := x.repos.folded[repository]
		return func(repo uint32) bool { return ok && repo == id }
	}
	matches := make([]bool, len(x.repos.display))
	for name, id := range x.repos.folded {
		matches[id] = strings.HasPrefix(name, repository) && name[len(repository)] == '/'
	}
	return func(repo uint32) bool { return repo != noLabel && matches[repo] }
}

type repositoryCount struct{ commits, events, refs int }

func (x *activityIndex) summarize(period statPeriod, tz int, repository string, now time.Time) statistics {
	x.mu.RLock()
	defer x.mu.RUnlock()
	last := period.last(now)
	out := statistics{GeneratedAt: now.Format(time.RFC3339), Range: period.name, Repository: repository,
		From: period.start.Format(time.RFC3339), Until: last.Format(time.RFC3339), BucketSeconds: int64(period.bucket / time.Second),
		EventTypes: []statCount{}, RefKinds: []statCount{}, EmailDomains: []statCount{}, TopRepositories: []statRepository{},
		TopActors: []statCount{}, TopAuthors: []statAuthor{}, RecentRewrites: []refRow{}}
	count := int((period.end.Sub(period.start) + period.bucket - 1) / period.bucket)
	series := func(start time.Time) []statBucket {
		list := make([]statBucket, count)
		for i := range list {
			list[i].Start = start.Add(time.Duration(i) * period.bucket).Format(time.RFC3339)
		}
		return list
	}
	out.Series, out.PreviousSeries = series(period.start), series(period.before())
	start, until, before := period.start.UnixMilli(), last.UnixMilli(), period.before().UnixMilli()
	beforeUntil := before + until - start
	bucket := period.bucket.Milliseconds()
	hourAgo, dayAgo, present := now.Add(-time.Hour).UnixMilli(), now.Add(-day).UnixMilli(), now.UnixMilli()
	included := x.selected(repository)
	// place finds the bucket for a time and the totals it counts toward. The
	// previous series is complete, while its totals stop at the same elapsed
	// time as the current period.
	place := func(at int64) (*statBucket, *statTotals) {
		switch {
		case at >= start && at <= until:
			return &out.Series[(at-start)/bucket], &out.Totals
		case at >= before && at < start:
			b := &out.PreviousSeries[(at-before)/bucket]
			if at > beforeUntil {
				return b, nil
			}
			return b, &out.Previous
		}
		return nil, nil
	}
	repos := make([]repositoryCount, len(x.repos.display))
	oldRepos := make([]bool, len(repos))
	summary := map[string]int{"commits_hour": 0, "events_hour": 0, "pushes_hour": 0, "ref_changes_hour": 0, "commits_day": 0, "events_day": 0, "ref_changes_day": 0}
	recent := func(name string, at int64) {
		if at >= dayAgo && at <= present {
			summary[name+"_day"]++
			if at >= hourAgo {
				summary[name+"_hour"]++
			}
		}
	}

	push, hasPush := x.types.folded["pushevent"]
	kinds := make([]int, len(x.types.display))
	actors, oldActors := make([]int, len(x.actors.display)), make([]bool, len(x.actors.display))
	for _, e := range x.events {
		if e.at < before && e.at < dayAgo || !included(e.repo) {
			continue
		}
		recent("events", e.at)
		isPush := hasPush && e.kind == push
		if isPush && e.at >= hourAgo && e.at <= present {
			summary["pushes_hour"]++
		}
		b, totals := place(e.at)
		if b == nil {
			continue
		}
		b.Events++
		if totals == nil {
			continue
		}
		totals.Events++
		if isPush {
			totals.Pushes++
		}
		if totals == &out.Previous {
			if e.actor != noLabel {
				oldActors[e.actor] = true
			}
			if e.repo != noLabel {
				oldRepos[e.repo] = true
			}
			continue
		}
		kinds[e.kind]++
		if e.actor != noLabel {
			actors[e.actor]++
		}
		if e.repo != noLabel {
			repos[e.repo].events++
		}
	}

	type author struct {
		commits int
		name    string
		first   int64
		before  bool
	}
	authors := make([]author, len(x.emails.display))
	for i := range authors {
		authors[i].first = math.MaxInt64
	}
	shift := int64(tz) * 60000
	seen := make(map[uint64]struct{}) // forks share commits
	for _, c := range x.commits {
		if c.at == noTime || !included(c.repo) {
			continue
		}
		var a *author
		if c.author != noLabel {
			a = &authors[x.authorEmail[c.author]]
			a.first = min(a.first, c.at)
		}
		b, totals := place(c.at)
		isRecent := c.at >= dayAgo && c.at <= present
		if b == nil && !isRecent {
			continue
		}
		if totals == &out.Totals {
			repos[c.repo].commits++
			if a != nil {
				_, name, _ := strings.Cut(x.authors.display[c.author], "\x00")
				if a.name == "" || name < a.name {
					a.name = name
				}
			}
		} else if totals != nil {
			oldRepos[c.repo] = true
		}
		if _, again := seen[c.sha]; again {
			continue
		}
		seen[c.sha] = struct{}{}
		if isRecent {
			recent("commits", c.at)
		}
		if b == nil {
			continue
		}
		b.Commits++
		if totals == nil {
			continue
		}
		totals.Commits++
		if totals == &out.Previous {
			if a != nil {
				a.before = true
			}
			continue
		}
		if a != nil {
			a.commits++
		}
		local := time.UnixMilli(c.at + shift).UTC()
		out.Heatmap[local.Weekday()][local.Hour()]++
	}

	var refKinds [refKindCount]int
	for _, r := range x.refs {
		if !included(r.repo) {
			continue
		}
		recent("ref_changes", r.at)
		b, totals := place(r.at)
		if b == nil {
			continue
		}
		b.RefChanges++
		if r.kind == refForcePush {
			b.ForcePushes++
		}
		if totals == nil {
			continue
		}
		totals.RefChanges++
		switch r.kind {
		case refForcePush:
			totals.ForcePushes++
		case refDelete:
			totals.Deletions++
		}
		if totals == &out.Previous {
			oldRepos[r.repo] = true
			continue
		}
		refKinds[r.kind]++
		repos[r.repo].refs++
	}

	top := func(names []string, counts []int, limit int) []statCount {
		list := []statCount{}
		for id, n := range counts {
			if n > 0 {
				list = append(list, statCount{names[id], n})
			}
		}
		slices.SortFunc(list, func(a, b statCount) int {
			return cmp.Or(cmp.Compare(b.Count, a.Count), strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label)))
		})
		return list[:min(len(list), limit)]
	}
	out.EventTypes = top(x.types.display, kinds, 12)
	out.TopActors = top(x.actors.display, actors, 10)
	out.RefKinds = top(refKindNames[:], refKinds[:], int(refKindCount))
	for id := range actors {
		out.Totals.People += b2i(actors[id] > 0)
		out.Previous.People += b2i(oldActors[id])
	}
	domains, fresh := map[string]int{}, 0
	for id, a := range authors {
		out.Previous.Authors += b2i(a.before)
		if a.commits == 0 {
			continue
		}
		out.Totals.Authors++
		fresh += b2i(a.first >= start)
		email := x.emails.display[id]
		out.TopAuthors = append(out.TopAuthors, statAuthor{a.name, email, a.commits})
		if at := strings.LastIndexByte(email, '@'); at >= 0 && at+1 < len(email) {
			domains[strings.ToLower(email[at+1:])] += a.commits
		}
	}
	// A first commit is known only once all history has loaded.
	if x.coverage.Load() == math.MinInt64 {
		out.NewAuthors = &fresh
	}
	slices.SortFunc(out.TopAuthors, func(a, b statAuthor) int {
		return cmp.Or(cmp.Compare(b.Commits, a.Commits), strings.Compare(a.Email, b.Email))
	})
	out.TopAuthors = out.TopAuthors[:min(len(out.TopAuthors), 10)]
	var domainNames []string
	var domainCounts []int
	for name, n := range domains {
		domainNames, domainCounts = append(domainNames, name), append(domainCounts, n)
	}
	out.EmailDomains = top(domainNames, domainCounts, 8)
	for id, r := range repos {
		out.Previous.Repositories += b2i(oldRepos[id])
		if r == (repositoryCount{}) {
			continue
		}
		out.Totals.Repositories++
		owner, name, _ := strings.Cut(x.repos.display[id], "/")
		out.TopRepositories = append(out.TopRepositories, statRepository{owner, name, r.events, r.commits, r.refs})
	}
	slices.SortFunc(out.TopRepositories, func(a, b statRepository) int {
		return cmp.Or(cmp.Compare(b.Events+b.Commits+b.RefChanges, a.Events+a.Commits+a.RefChanges),
			strings.Compare(strings.ToLower(a.Owner+"/"+a.Name), strings.ToLower(b.Owner+"/"+b.Name)))
	})
	out.TopRepositories = out.TopRepositories[:min(len(out.TopRepositories), 10)]
	summary["force_pushes"], summary["deletions"] = out.Totals.ForcePushes, out.Totals.Deletions
	summary["active_people"], summary["active_repositories"] = out.Totals.People, out.Totals.Repositories
	out.Summary = summary
	return out
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

const calendarWeeks = 53
const calendarTTL = 10 * time.Minute

type calendarDay struct {
	Date       string `json:"date"`
	Commits    int    `json:"commits"`
	Events     int    `json:"events"`
	RefChanges int    `json:"ref_changes"`
}

// calendar counts activity per local day for a year, starting on a Monday.
func (p *Server) calendar(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	tz, err := timeZone(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	repository, err := repositoryFilter(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	start := func(now time.Time) time.Time {
		offset := time.Duration(tz) * time.Minute
		return now.Add(offset).Truncate(7 * day).Add(-(calendarWeeks - 1) * 7 * day).Add(-offset)
	}
	if !p.activitySince(w, r, start(time.Now()).UnixMilli()) {
		return
	}
	p.statCache.serve(w, r, "calendar|"+strconv.Itoa(tz)+"|"+repository, calendarTTL, "cannot compute the calendar", func(now time.Time) (any, error) {
		if err := p.activity.update(r.Context(), p.reports[2]); err != nil {
			return nil, err
		}
		return map[string]any{"days": p.activity.days(start(now), tz, repository, now)}, nil
	})
}

func (x *activityIndex) days(start time.Time, tz int, repository string, now time.Time) []calendarDay {
	x.mu.RLock()
	defer x.mu.RUnlock()
	days := make([]calendarDay, now.Sub(start)/day+1)
	for i := range days {
		days[i].Date = start.Add(time.Duration(tz)*time.Minute + time.Duration(i)*day).Format(time.DateOnly)
	}
	from, until, included := start.UnixMilli(), now.UnixMilli(), x.selected(repository)
	place := func(at int64, repo uint32) *calendarDay {
		if at < from || at > until || !included(repo) {
			return nil
		}
		return &days[(at-from)/day.Milliseconds()]
	}
	seen := make(map[uint64]struct{})
	for _, c := range x.commits {
		if d := place(c.at, c.repo); d != nil {
			if _, again := seen[c.sha]; !again {
				seen[c.sha] = struct{}{}
				d.Commits++
			}
		}
	}
	for _, e := range x.events {
		if d := place(e.at, e.repo); d != nil {
			d.Events++
		}
	}
	for _, r := range x.refs {
		if d := place(r.at, r.repo); d != nil {
			d.RefChanges++
		}
	}
	return days
}
