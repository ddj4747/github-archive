package poll

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"githubarchive/internal/github"
	"githubarchive/internal/model"
	"githubarchive/internal/repolylog"
	"githubarchive/internal/store"
)

var runRepo = PollRepo
var runUser = PollUser
var runAuthenticatedUser = PollAuthenticatedUser
var runDiscovery = PollDiscovery

// Bound a single target so a stalled Git process cannot block the rest forever.
const targetTimeout = 30 * time.Minute

// Repository polls mostly wait on Git network round trips, so a few run at
// once. Event feeds and discovery pages run one at a time on the scheduler.
var repoWorkers = 4

const (
	// Auto-added people and their repositories share one evenly paced
	// rotation. Its period is the number of targets times a per-target share,
	// and is never shorter than friendMinPeriod.
	friendMinPeriod = time.Hour
	friendItemShare = 1500 * time.Millisecond
	// Repository lists change rarely; new repositories also show up as
	// CreateEvents in the owner's feed, which requests an earlier scan.
	minDiscoveryInterval = 15 * time.Minute
	discoveredRefresh    = 5 * time.Minute
	schedulePublish      = 5 * time.Second
	recentJobs           = 25
	// One stalled poll must not stretch the rotation for long.
	maxPollSample = 2 * time.Minute
)

// friendShare leaves about half of the repository workers to selected people:
// each friend slot is sized to twice the average repository poll per worker.
func friendShare(avgRepoPoll time.Duration, workers int) time.Duration {
	return max(friendItemShare, 2*avgRepoPoll/time.Duration(max(workers, 1)))
}

func friendPeriod(items int, share time.Duration) time.Duration {
	return max(time.Duration(items)*share, friendMinPeriod)
}

type jobKind int

const (
	feedJob jobKind = iota
	discoveryJob
	repoJob
)

type job struct {
	kind       jobKind
	name       string
	target     string
	reason     string
	failed     bool
	friend     bool
	interval   time.Duration
	last       time.Time
	more       bool
	busy       bool
	started    time.Time
	triggered  bool
	discovered bool
	scope      string
	repo       model.Repository
	dir        func() (string, error)
	poll       func(context.Context) error
}

type scheduler struct {
	ctx        context.Context
	dataRoot   string
	token      string
	db         *store.Store
	client     *github.Client
	jobs       []*job
	repos      map[string]*job
	discovery  map[string]*job
	sources    map[string]model.User
	explicit   map[string]bool
	triggers   []*job
	workers    int
	free       int
	done       chan *job
	wg         sync.WaitGroup
	refreshAt  time.Time
	publishAt  time.Time
	friends    int
	avgRepo    time.Duration
	period     time.Duration
	spacing    time.Duration
	nextFriend time.Time
	startedAt  time.Time
	published  time.Time
	recent     []store.ScheduleJob
	history    []finishedJob
}

type finishedJob struct {
	at     time.Time
	kind   string
	friend bool
	failed bool
}

func repoKey(owner, name string) string { return strings.ToLower(owner + "/" + name) }

func withDefault(d time.Duration) time.Duration {
	if d <= 0 {
		return model.DefaultPollInterval
	}
	return d
}

// Run schedules people selected in the configuration ahead of auto-added
// friends. Selected feeds poll at their interval; friends rotate evenly.
func Run(ctx context.Context, dataRoot string, repos []model.Repository, users []model.User, token string, db *store.Store, client *github.Client) error {
	if len(repos) == 0 && len(users) == 0 {
		<-ctx.Done()
		return nil
	}
	workers := max(repoWorkers, 1)
	s := &scheduler{ctx: ctx, dataRoot: dataRoot, token: token, db: db, client: client, workers: workers, free: workers, done: make(chan *job, workers),
		repos: map[string]*job{}, discovery: map[string]*job{}, sources: map[string]model.User{}, explicit: map[string]bool{}, startedAt: time.Now().UTC()}
	for _, r := range repos {
		r := r
		r.PollInterval = withDefault(r.PollInterval)
		s.explicit[repoKey(r.Owner, r.Name)] = true
		s.addRepo(&job{kind: repoJob, interval: r.PollInterval}, r)
	}
	for _, u := range users {
		u := u
		u.PollInterval = withDefault(u.PollInterval)
		dir := func() (string, error) { return u.UserDir(dataRoot) }
		scope := model.UserScope(u.Login)
		s.jobs = append(s.jobs, &job{kind: feedJob, name: "feed", target: u.Login, friend: u.AutoAdded, interval: u.PollInterval, scope: scope, dir: dir, poll: func(pollCtx context.Context) error {
			return runUser(pollCtx, dataRoot, token, u, db, client)
		}})
		if u.AuthenticatedEvents && token != "" {
			s.jobs = append(s.jobs, &job{kind: feedJob, name: "authenticated_feed", target: u.Login, friend: u.AutoAdded, interval: u.PollInterval, scope: scope, dir: dir, poll: func(pollCtx context.Context) error {
				return runAuthenticatedUser(pollCtx, dataRoot, token, u, db, client)
			}})
		}
		if u.DiscoverRepositories {
			s.sources[strings.ToLower(u.Login)] = u
			j := &job{kind: discoveryJob, name: "discovery", target: u.Login, friend: u.AutoAdded, interval: max(u.PollInterval, minDiscoveryInterval), dir: dir}
			j.poll = func(pollCtx context.Context) error {
				j.more = false
				more, err := runDiscovery(pollCtx, u, db, client)
				if err == nil {
					j.more = more
					s.refreshAt = time.Time{}
				}
				return err
			}
			s.discovery[strings.ToLower(u.Login)] = j
			s.jobs = append(s.jobs, j)
		}
	}
	s.retune(time.Now())
	defer s.wg.Wait()
	for ctx.Err() == nil {
		s.collect()
		now := time.Now()
		if db != nil && len(s.sources) > 0 && !now.Before(s.refreshAt) {
			s.refresh(now)
		}
		if db != nil && !now.Before(s.publishAt) {
			s.publish(now)
		}
		if !s.runNext(now) {
			s.wait(now)
		}
	}
	return nil
}

func (s *scheduler) addRepo(j *job, r model.Repository) {
	j.repo, j.name, j.target = r, "repository", r.Owner+"/"+r.Name
	j.dir = func() (string, error) { return r.RepoDir(s.dataRoot) }
	j.poll = func(pollCtx context.Context) error { return runRepo(pollCtx, s.dataRoot, s.token, r, s.db, s.client) }
	s.repos[repoKey(r.Owner, r.Name)] = j
	s.jobs = append(s.jobs, j)
}

// refresh adds newly discovered repositories. Poll times come from the
// archive, so a restart continues the rotation instead of starting over.
func (s *scheduler) refresh(now time.Time) {
	list, err := s.db.ListDiscovered()
	if err != nil {
		s.refreshAt = now.Add(time.Minute)
		return
	}
	s.refreshAt = now.Add(discoveredRefresh)
	added := false
	for _, d := range list {
		key := repoKey(d.Repo.Owner, d.Repo.Name)
		if s.repos[key] != nil || s.explicit[key] {
			continue
		}
		u, ok := s.sources[strings.ToLower(d.Source)]
		if !ok || excluded(u, d.Repo.Name) {
			continue
		}
		r := d.Repo
		r.PollInterval = u.PollInterval
		s.addRepo(&job{kind: repoJob, friend: u.AutoAdded, interval: u.PollInterval, last: d.LastPolled, discovered: true}, r)
		added = true
	}
	if added {
		s.retune(now)
	}
}

func excluded(u model.User, name string) bool {
	for _, x := range u.ExcludeRepositories {
		if strings.EqualFold(x, name) {
			return true
		}
	}
	return false
}

// retune spreads the friend rotation so one friend target starts per slot.
func (s *scheduler) retune(now time.Time) {
	s.friends = 0
	for _, j := range s.jobs {
		if j.friend {
			s.friends++
		}
	}
	s.resize(now)
}

func (s *scheduler) resize(now time.Time) {
	if s.friends == 0 {
		s.spacing = 0
		return
	}
	s.period = friendPeriod(s.friends, friendShare(s.avgRepo, s.workers))
	s.spacing = s.period / time.Duration(s.friends)
	if s.nextFriend.IsZero() {
		s.nextFriend = now
	}
}

// publish records the current plan so the panel can show it. Failure only
// delays the next attempt.
func (s *scheduler) publish(now time.Time) {
	s.publishAt, s.published = now.Add(schedulePublish), now
	v := store.Schedule{UpdatedAt: now.UTC(), Workers: s.workers, FriendTargets: s.friends, RepositoriesBusy: s.workers - s.free,
		TriggeredWaiting: len(s.triggers), AverageRepoPollMs: s.avgRepo.Milliseconds(), StartedAt: s.startedAt,
		Running: []store.ScheduleJob{}, Recent: make([]store.ScheduleJob, 0, len(s.recent)), LastHour: []store.ScheduleCount{}}
	v.SelectedTargets = len(s.jobs) - s.friends
	if s.friends > 0 {
		v.FriendPeriodSec, v.FriendSpacingMs = int64(s.period/time.Second), s.spacing.Milliseconds()
		next := s.nextFriend.UTC()
		v.NextFriendAt = &next
	}
	for _, j := range s.jobs {
		switch {
		case j.busy:
			v.Running = append(v.Running, store.ScheduleJob{Kind: j.name, Target: j.target, Reason: j.reason, Friend: j.friend, Started: j.started.UTC()})
			if j.friend {
				v.FriendFresh++
			}
		case j.friend:
			if !j.last.IsZero() && now.Sub(j.last) < s.period {
				v.FriendFresh++
			}
		case j.kind == repoJob && s.due(j, now):
			v.SelectedDue++
		}
	}
	sort.Slice(v.Running, func(a, b int) bool { return v.Running[a].Started.Before(v.Running[b].Started) })
	for i := len(s.recent) - 1; i >= 0; i-- {
		v.Recent = append(v.Recent, s.recent[i])
	}
	cutoff, kept := now.Add(-time.Hour), 0
	counts := map[[2]string]*store.ScheduleCount{}
	for _, f := range s.history {
		if f.at.Before(cutoff) {
			continue
		}
		s.history[kept] = f
		kept++
		key := [2]string{f.kind, fmt.Sprint(f.friend)}
		c := counts[key]
		if c == nil {
			c = &store.ScheduleCount{Kind: f.kind, Friend: f.friend}
			counts[key] = c
		}
		c.Done++
		if f.failed {
			c.Failed++
		}
	}
	s.history = s.history[:kept]
	for _, c := range counts {
		v.LastHour = append(v.LastHour, *c)
	}
	sort.Slice(v.LastHour, func(a, b int) bool {
		x, y := v.LastHour[a], v.LastHour[b]
		return x.Kind < y.Kind || x.Kind == y.Kind && !x.Friend && y.Friend
	})
	_ = s.db.SetSchedule(v)
}

func (s *scheduler) record(j *job) {
	s.recent = append(s.recent, store.ScheduleJob{Kind: j.name, Target: j.target, Reason: j.reason, Friend: j.friend,
		Started: j.started.UTC(), DurationMs: max(j.last.Sub(j.started).Milliseconds(), 1), Failed: j.failed})
	if len(s.recent) > recentJobs {
		s.recent = append(s.recent[:0], s.recent[len(s.recent)-recentJobs:]...)
	}
	s.history = append(s.history, finishedJob{at: j.last, kind: j.name, friend: j.friend, failed: j.failed})
}

func (s *scheduler) due(j *job, now time.Time) bool {
	return !j.busy && (j.last.IsZero() || now.Sub(j.last) >= j.interval)
}

// oldest prefers continuations and never-polled jobs, then the longest wait.
func (s *scheduler) oldest(match func(*job) bool) *job {
	var best *job
	var bestAt time.Time
	for _, j := range s.jobs {
		if j.busy || !match(j) {
			continue
		}
		at := j.last
		if j.more {
			at = time.Time{}
		}
		if best == nil || at.Before(bestAt) {
			best, bestAt = j, at
		}
	}
	return best
}

func (s *scheduler) runNext(now time.Time) bool {
	if j := s.oldest(func(j *job) bool { return j.kind == feedJob && !j.friend && s.due(j, now) }); j != nil {
		s.run(j, "selected interval")
		return true
	}
	if s.free > 0 {
		for i, j := range s.triggers {
			if !j.busy {
				s.triggers = append(s.triggers[:i], s.triggers[i+1:]...)
				j.triggered = false
				s.run(j, "activity in feed")
				return true
			}
		}
	}
	if j := s.oldest(func(j *job) bool { return j.kind == discoveryJob && (j.more || !j.friend && s.due(j, now)) }); j != nil {
		reason := "selected interval"
		if j.more {
			reason = "continuing scan"
		} else if j.last.IsZero() && !j.friend {
			reason = "first scan"
		}
		s.run(j, reason)
		return true
	}
	if s.spacing > 0 && !now.Before(s.nextFriend) {
		j := s.oldest(func(j *job) bool { return j.friend && (j.last.IsZero() || now.Sub(j.last) >= s.period/2) })
		switch {
		case j == nil:
			s.nextFriend = now.Add(s.spacing)
		case j.kind != repoJob || s.free > 0:
			s.nextFriend = now.Add(s.spacing)
			s.run(j, "friend rotation")
			return true
		default:
			// Wait for a worker rather than letting selected repositories take this slot.
			return false
		}
	}
	if s.free > 0 {
		if j := s.oldest(func(j *job) bool { return j.kind == repoJob && !j.friend && s.due(j, now) }); j != nil {
			s.run(j, "selected interval")
			return true
		}
	}
	return false
}

func (s *scheduler) run(j *job, reason string) {
	j.busy, j.started, j.reason = true, time.Now(), reason
	if j.kind == repoJob {
		s.free--
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			j.failed = runTarget(s.ctx, j.dir, s.token, j.poll)
			s.done <- j
		}()
		return
	}
	var mark int64
	watch := s.db != nil && j.kind == feedJob && !j.friend
	if watch {
		var err error
		if mark, err = s.db.LastEventRowID(); err != nil {
			watch = false
		}
	}
	// Inline polls block the loop, so show them before they start.
	if s.db != nil && j.started.Sub(s.published) >= time.Second {
		s.publish(j.started)
	}
	j.failed = runTarget(s.ctx, j.dir, s.token, j.poll)
	j.busy, j.last = false, time.Now()
	if s.ctx.Err() == nil {
		s.record(j)
	}
	if watch && s.ctx.Err() == nil {
		s.trigger(j.scope, mark)
	}
}

// trigger queues tracked repositories that a selected person's feed just
// showed moving, and requests a discovery scan for unknown repositories they own.
func (s *scheduler) trigger(scope string, after int64) {
	repos, err := s.db.RefEventReposSince(scope, after)
	if err != nil {
		return
	}
	for _, r := range repos {
		j := s.repos[repoKey(r.Owner, r.Name)]
		if j == nil {
			if d := s.discovery[strings.ToLower(r.Owner)]; d != nil && !d.friend {
				d.last = time.Time{}
			}
			continue
		}
		if !j.triggered {
			j.triggered = true
			s.triggers = append(s.triggers, j)
		}
	}
}

func (s *scheduler) finish(j *job) {
	j.busy = false
	s.free++
	j.last = time.Now()
	sample := min(j.last.Sub(j.started), maxPollSample)
	if s.avgRepo == 0 {
		s.avgRepo = sample
	} else {
		s.avgRepo += (sample - s.avgRepo) / 10
	}
	s.resize(j.last)
	if s.ctx.Err() == nil {
		s.record(j)
	}
	if j.discovered && s.db != nil && s.ctx.Err() == nil {
		if err := s.db.MarkDiscoveredPolled(j.repo.Owner, j.repo.Name, j.last); err != nil {
			logFailure(j.dir, s.token, err.Error())
		}
	}
}

func (s *scheduler) collect() {
	for {
		select {
		case j := <-s.done:
			s.finish(j)
		default:
			return
		}
	}
}

func (s *scheduler) wait(now time.Time) {
	next := now.Add(time.Hour)
	consider := func(t time.Time) {
		if t.Before(next) {
			next = t
		}
	}
	for _, j := range s.jobs {
		if j.busy || j.friend {
			continue
		}
		if j.kind != repoJob || s.free > 0 {
			consider(j.last.Add(j.interval))
		}
	}
	if s.spacing > 0 && s.nextFriend.After(now) {
		consider(s.nextFriend)
	}
	if s.db != nil && len(s.sources) > 0 {
		consider(s.refreshAt)
	}
	if s.db != nil {
		consider(s.publishAt)
	}
	// Anything already due is waiting for a worker, which signals on done.
	d := max(next.Sub(now), 50*time.Millisecond)
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-s.ctx.Done():
	case <-t.C:
	case j := <-s.done:
		s.finish(j)
	}
}

// runTarget reports whether the poll failed; deferred polls are not failures.
func runTarget(ctx context.Context, dir func() (string, error), token string, poll func(context.Context) error) (failed bool) {
	pollCtx, cancel := context.WithTimeout(ctx, targetTimeout)
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			logFailure(dir, token, fmt.Sprintf("panic: %v", p))
			failed = true
		}
	}()
	if err := poll(pollCtx); err != nil && ctx.Err() == nil {
		var deferred *github.PollDeferredError
		if !errors.As(err, &deferred) {
			logFailure(dir, token, err.Error())
			return true
		}
	}
	return false
}

func logFailure(dir func() (string, error), token, message string) {
	if token != "" {
		message = strings.ReplaceAll(message, token, "[redacted]")
	}
	path, err := dir()
	if err != nil {
		return
	}
	log, err := repolylog.Open(path)
	if err != nil {
		return
	}
	defer log.Close()
	_ = log.Append("error: " + message)
}
