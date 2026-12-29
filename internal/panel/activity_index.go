package panel

import (
	"context"
	"database/sql"
	"errors"
	"hash/maphash"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// activityIndex keeps one small record per commit, event and ref change, so
// that any period, comparison or repository filter is a single pass over
// memory. The archive only gains rows. The newest days load first through the
// time indexes, which lets short periods answer while older history loads.
type activityIndex struct {
	mu      sync.RWMutex
	seed    maphash.Seed
	repos   labels
	actors  labels
	types   labels
	emails  labels
	authors labels // email, a zero byte, then the author name
	// authorEmail maps an authors id to its emails id.
	authorEmail []uint32

	commits  []commitFact
	events   []eventFact
	refs     []refFact
	commitAt map[uint64]uint32
	eventAt  map[uint64]uint32
	refAt    map[int64]uint32

	refresh                       sync.Mutex
	marked                        bool
	evidenceRow, eventRow, refRow int64

	// Everything since coverage, in Unix milliseconds, has been loaded.
	coverage    atomic.Int64
	done, total atomic.Int64
	once        sync.Once
	loading     sync.WaitGroup
	changed     chan struct{} // closed and replaced when coverage grows
}

const noTime, noLabel = math.MinInt64, math.MaxUint32

type commitFact struct {
	at     int64
	sha    uint64
	repo   uint32
	author uint32
	// Dates and authors from Git replace those claimed by an event payload.
	gitDate, gitAuthor bool
}
type eventFact struct {
	at                int64
	repo, actor, kind uint32
}
type refFact struct {
	at   int64
	repo uint32
	kind refKind
}
type refKind uint8

const (
	refUpdate refKind = iota
	refCreate
	refForcePush
	refDelete
	refKindCount
)

var refKindNames = [refKindCount]string{"update", "create", "force_push", "delete"}

// labels interns case-insensitive names. The first spelling in byte order is
// kept for display.
type labels struct {
	raw, folded map[string]uint32
	display     []string
}

func newLabels() labels { return labels{raw: map[string]uint32{}, folded: map[string]uint32{}} }

func (l *labels) id(raw []byte) uint32 {
	if id, ok := l.raw[string(raw)]; ok {
		return id
	}
	value := string(raw)
	key := strings.ToLower(value)
	id, ok := l.folded[key]
	if !ok {
		id = uint32(len(l.display))
		l.folded[key] = id
		l.display = append(l.display, value)
	} else if value < l.display[id] {
		l.display[id] = value
	}
	l.raw[value] = id
	return id
}

func newActivityIndex() *activityIndex {
	x := &activityIndex{seed: maphash.MakeSeed(), repos: newLabels(), actors: newLabels(), types: newLabels(), emails: newLabels(), authors: newLabels(),
		commitAt: map[uint64]uint32{}, eventAt: map[uint64]uint32{}, refAt: map[int64]uint32{}, changed: make(chan struct{})}
	x.coverage.Store(math.MaxInt64)
	return x
}

func (x *activityIndex) progress() float64 {
	total := x.total.Load()
	if total == 0 {
		return 0
	}
	return min(float64(x.done.Load())/float64(total), 1)
}

const sqlMillis = `COALESCE(CAST(round((julianday(at)-2440587.5)*86400000) AS INTEGER),-9223372036854775808)`

const commitColumns = `role='author',person,email,owner,name,sha,source='git',` + sqlMillis
const eventColumns = `event_id,event_type,login,repo_owner,repo_name,` + sqlMillis

// The first mirror of a repository records every existing branch and tag as
// created; those are excluded so statistics show changes, not initial syncs.
const refFacts = `SELECT t.change_id,c.owner,c.name,t.kind,CAST(round((julianday(t.at)-2440587.5)*86400000) AS INTEGER)
	FROM ref_timeline t %s CROSS JOIN ref_changes c ON c.rowid=t.change_id
	WHERE t.source='observation' AND julianday(t.at) IS NOT NULL AND
	CASE WHEN t.kind='create' THEN julianday(t.at)-julianday((
		SELECT min(f.detected_at) FROM ref_observations f WHERE f.owner=c.owner AND f.name=c.name
	))>=2.0/1440 ELSE 1 END AND `

func (x *activityIndex) repository(buffer *[]byte, owner, name []byte) uint32 {
	*buffer = append(append(append((*buffer)[:0], owner...), '/'), name...)
	return x.repos.id(*buffer)
}

// each scans rows under the lock in short batches, so readers never wait for
// a whole load.
func (x *activityIndex) each(ctx context.Context, db *sql.DB, q string, args, targets []any, row func()) error {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for more := true; more; {
		x.mu.Lock()
		for range 256 {
			if more = rows.Next(); !more {
				break
			}
			if err = rows.Scan(targets...); err != nil {
				break
			}
			row()
		}
		x.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return rows.Err()
}

func (x *activityIndex) readCommits(ctx context.Context, db *sql.DB, q string, args ...any) error {
	var isAuthor, git bool
	var person, email, owner, name, sha sql.RawBytes
	var at int64
	var buffer []byte
	return x.each(ctx, db, q, args, []any{&isAuthor, &person, &email, &owner, &name, &sha, &git, &at}, func() {
		repo := x.repository(&buffer, owner, name)
		hash := maphash.Bytes(x.seed, sha)
		// Mix the repository into the commit hash; forks share commits.
		key := hash ^ (uint64(repo)+1)*0x9e3779b97f4a7c15
		id, ok := x.commitAt[key]
		if !ok {
			id = uint32(len(x.commits))
			x.commits = append(x.commits, commitFact{at: noTime, sha: hash, repo: repo, author: noLabel})
			x.commitAt[key] = id
		}
		c := &x.commits[id]
		if isAuthor {
			if c.author == noLabel || git && !c.gitAuthor {
				buffer = append(append(append(buffer[:0], email...), 0), person...)
				c.author, c.gitAuthor = x.authors.id(buffer), git
				if int(c.author) == len(x.authorEmail) {
					x.authorEmail = append(x.authorEmail, x.emails.id(email))
				}
			}
		} else if at != noTime && (c.at == noTime || git && !c.gitDate || git == c.gitDate && at < c.at) {
			c.at, c.gitDate = at, git
		}
	})
}

func (x *activityIndex) readEvents(ctx context.Context, db *sql.DB, q string, args ...any) error {
	var event, kind, login, owner, name sql.RawBytes
	var at int64
	var buffer []byte
	return x.each(ctx, db, q, args, []any{&event, &kind, &login, &owner, &name, &at}, func() {
		x.done.Add(1)
		// The same event arrives through repository and user feeds.
		key := maphash.Bytes(x.seed, event)
		if _, ok := x.eventAt[key]; ok || at == noTime {
			return
		}
		e := eventFact{at: at, kind: x.types.id(kind), actor: noLabel, repo: noLabel}
		if len(login) > 0 {
			e.actor = x.actors.id(login)
		}
		if len(owner) > 0 && len(name) > 0 {
			e.repo = x.repository(&buffer, owner, name)
		}
		x.eventAt[key] = uint32(len(x.events))
		x.events = append(x.events, e)
	})
}

func (x *activityIndex) readRefs(ctx context.Context, db *sql.DB, q string, args ...any) error {
	var change, at int64
	var owner, name, kind sql.RawBytes
	var buffer []byte
	return x.each(ctx, db, q, args, []any{&change, &owner, &name, &kind, &at}, func() {
		x.done.Add(1)
		if _, ok := x.refAt[change]; ok {
			return
		}
		r := refFact{at: at, repo: x.repository(&buffer, owner, name)}
		switch string(kind) {
		case "create":
			r.kind = refCreate
		case "force_push":
			r.kind = refForcePush
		case "delete":
			r.kind = refDelete
		}
		x.refAt[change] = uint32(len(x.refs))
		x.refs = append(x.refs, r)
	})
}

func maxRows(ctx context.Context, db *sql.DB) (evidence, events, refs int64, err error) {
	err = db.QueryRowContext(ctx, `SELECT COALESCE((SELECT max(rowid) FROM commit_user_evidence),0),
		COALESCE((SELECT max(rowid) FROM activity_events),0),COALESCE((SELECT max(change_id) FROM ref_timeline),0)`).Scan(&evidence, &events, &refs)
	return
}

// Later stages repeat nothing already indexed, so a failed stage can be
// started again. The first two match the default period and thirty days, each
// with the period before it.
var activityStages = []time.Duration{50 * time.Hour, 62 * 24 * time.Hour, 0}

const commitChunk = 20000

func (x *activityIndex) load(ctx context.Context, commitDB, eventDB *sql.DB) error {
	x.refresh.Lock()
	if !x.marked {
		evidence, events, refs, err := maxRows(ctx, commitDB)
		if err != nil {
			x.refresh.Unlock()
			return err
		}
		x.evidenceRow, x.eventRow, x.refRow, x.marked = evidence, events, refs, true
	}
	last := x.evidenceRow
	x.total.Store(x.evidenceRow + x.eventRow + x.refRow)
	x.refresh.Unlock()
	x.done.Store(0)

	now, until := time.Now(), "9999-01-01"
	for _, span := range activityStages {
		coverage, from := int64(math.MinInt64), "0000-01-01"
		if span > 0 {
			coverage, from = now.Add(-span).UnixMilli(), sqlTime(now.Add(-span))
		}
		if x.coverage.Load() <= coverage {
			until = from
			continue
		}
		ctx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		var commits, events error
		wg.Go(func() {
			if span > 0 {
				commits = x.readCommits(ctx, commitDB, `SELECT `+commitColumns+` FROM commit_user_evidence INDEXED BY commit_user_evidence_committed
					WHERE role='committer' AND julianday(at)>=julianday(?1) AND julianday(at)<julianday(?2)`, from, until)
				if commits == nil {
					commits = x.readCommits(ctx, commitDB, `SELECT `+commitColumns+` FROM panel_author_time k
						CROSS JOIN commit_user_evidence a ON a.rowid=k.author_id
						WHERE k.committed>=julianday(?1) AND k.committed<julianday(?2)`, from, until)
				}
			} else {
				// Table order avoids a random read per commit. Chunks release
				// the read snapshot so the write-ahead log can be reused.
				for row := int64(0); row < last && commits == nil; row += commitChunk {
					commits = x.readCommits(ctx, commitDB, `SELECT `+commitColumns+` FROM commit_user_evidence NOT INDEXED
						WHERE rowid>?1 AND rowid<=?2 AND role IN ('committer','author')`, row, row+commitChunk)
					x.done.Add(min(commitChunk, last-row))
				}
			}
			if commits != nil {
				cancel()
			}
		})
		wg.Go(func() {
			events = x.readEvents(ctx, eventDB, `SELECT `+eventColumns+` FROM activity_events INDEXED BY event_summary_time
				WHERE julianday(at)>=julianday(?1) AND julianday(at)<julianday(?2)`, from, until)
			if events == nil {
				events = x.readRefs(ctx, eventDB, strings.Replace(refFacts, "%s", "INDEXED BY ref_time", 1)+
					`julianday(t.at)>=julianday(?1) AND julianday(t.at)<julianday(?2)`, from, until)
			}
			if events != nil {
				cancel()
			}
		})
		wg.Wait()
		cancel()
		if err := errors.Join(commits, events); err != nil {
			return err
		}
		x.mu.Lock()
		x.coverage.Store(coverage)
		close(x.changed)
		x.changed = make(chan struct{})
		x.mu.Unlock()
		until = from
	}
	return nil
}

// update adds rows written since the last call, through its own connection.
func (x *activityIndex) update(ctx context.Context, db *sql.DB) error {
	x.refresh.Lock()
	defer x.refresh.Unlock()
	if !x.marked {
		return nil
	}
	evidence, events, refs, err := maxRows(ctx, db)
	if err != nil {
		return err
	}
	if evidence > x.evidenceRow {
		if err := x.readCommits(ctx, db, `SELECT `+commitColumns+` FROM commit_user_evidence NOT INDEXED WHERE rowid>? AND role IN ('committer','author')`, x.evidenceRow); err != nil {
			return err
		}
		x.evidenceRow = evidence
	}
	if events > x.eventRow {
		if err := x.readEvents(ctx, db, `SELECT `+eventColumns+` FROM activity_events NOT INDEXED WHERE rowid>?`, x.eventRow); err != nil {
			return err
		}
		x.eventRow = events
	}
	if refs > x.refRow {
		if err := x.readRefs(ctx, db, strings.Replace(refFacts, "%s", "", 1)+`t.change_id>?`, x.refRow); err != nil {
			return err
		}
		x.refRow = refs
	}
	return nil
}

func (p *Server) startActivityIndex() {
	x := p.activity
	x.once.Do(func() {
		x.loading.Go(func() {
			for x.load(p.background, p.reports[0], p.reports[1]) != nil {
				select {
				case <-p.background.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
		})
	})
}

type indexBuilding struct {
	Building bool    `json:"building"`
	Progress float64 `json:"progress"`
}

// activitySince waits briefly for history back to a time in milliseconds,
// then asks the browser to try again. It reports whether the caller may read.
func (p *Server) activitySince(w http.ResponseWriter, r *http.Request, from int64) bool {
	p.startActivityIndex()
	timeout := time.After(1500 * time.Millisecond)
	for {
		p.activity.mu.RLock()
		ready, changed := p.activity.coverage.Load() <= from, p.activity.changed
		p.activity.mu.RUnlock()
		if ready {
			return true
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return false
		case <-timeout:
			w.Header().Set("Retry-After", "2")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			jsonReply(w, indexBuilding{true, p.activity.progress()})
			return false
		}
	}
}
