package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"githubarchive/internal/store"
)

// The browser refreshes every 10 seconds; several open tabs share one result.
const workersTTL = 3 * time.Second

type workerRepository struct {
	Owner   string `json:"owner"`
	Name    string `json:"name"`
	Commits int    `json:"commits"`
}

type workerQueue struct {
	Pending   int                `json:"pending"`
	Running   int                `json:"running"`
	Failed    int                `json:"failed"`
	Completed int                `json:"completed"`
	Active    []workerRepository `json:"active"`
	Errors    []statCount        `json:"errors"`
	Commits   int                `json:"commits"`
}

type workersStatus struct {
	GeneratedAt string `json:"generated_at"`
	Collector   struct {
		Running  bool   `json:"running"`
		State    string `json:"state"`
		LastSeen string `json:"last_seen"`
	} `json:"collector"`
	Schedule     *store.Schedule `json:"schedule"`
	Credentials  workerQueue     `json:"credentials"`
	CommitUsers  workerQueue     `json:"commit_users"`
	PushesQueued int             `json:"pushes_queued"`
	RefDates     struct {
		Running    bool `json:"running"`
		Indexed    int  `json:"indexed"`
		Unresolved int  `json:"unresolved"`
	} `json:"ref_dates"`
	FriendChecks struct {
		Last       string `json:"last"`
		CheckedDay int    `json:"checked_day"`
		Checked    int    `json:"checked"`
	} `json:"friend_checks"`
}

func (p *Server) workers(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	now := time.Now().UTC()
	p.statCache.mu.Lock()
	cached, hit := p.statCache.entries["workers"]
	p.statCache.mu.Unlock()
	if !hit || now.Sub(cached.at) >= workersTTL {
		result, err := p.computeWorkers(r.Context(), now)
		if err != nil {
			http.Error(w, "cannot read worker status", http.StatusInternalServerError)
			return
		}
		body, err := json.Marshal(result)
		if err != nil {
			http.Error(w, "cannot read worker status", http.StatusInternalServerError)
			return
		}
		cached = statisticsEntry{at: now, body: body}
		p.statCache.mu.Lock()
		if p.statCache.entries == nil {
			p.statCache.entries = map[string]statisticsEntry{}
		}
		p.statCache.entries["workers"] = cached
		p.statCache.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(cached.body)
}

func (p *Server) computeWorkers(ctx context.Context, now time.Time) (workersStatus, error) {
	var out workersStatus
	out.GeneratedAt = now.Format(time.RFC3339)
	cursor := func(feed string) (string, error) {
		var v string
		err := p.db.QueryRowContext(ctx, `SELECT cursor FROM poll_cursors WHERE feed=?`, feed).Scan(&v)
		if err == sql.ErrNoRows {
			return "", nil
		}
		return v, err
	}
	var err error
	if out.Collector.LastSeen, err = cursor(store.HeartbeatFeed); err != nil {
		return out, err
	}
	if out.Collector.State, err = cursor(store.WorkerStateFeed); err != nil {
		return out, err
	}
	if last, err := time.Parse(time.RFC3339Nano, out.Collector.LastSeen); err == nil {
		age := now.Sub(last)
		out.Collector.Running = out.Collector.State == "running" && age >= -time.Minute && age <= 30*time.Second
	}
	raw, err := cursor(store.ScheduleFeed)
	if err != nil {
		return out, err
	}
	if raw != "" {
		var plan store.Schedule
		if json.Unmarshal([]byte(raw), &plan) == nil {
			out.Schedule = &plan
		}
	}

	if out.Credentials, err = readQueue(ctx, p.credentialDB, "credential_queue", `SELECT count(*) FROM credential_commits c
		LEFT JOIN credential_commit_epochs e ON e.commit_id=c.rowid
		WHERE c.owner=?1 AND c.name=?2 AND COALESCE(e.epoch,0)=(SELECT epoch FROM credential_scanner_state WHERE id=1)`); err != nil {
		return out, err
	}
	if err := p.credentialDB.QueryRowContext(ctx, `SELECT count(*) FROM credential_commits c
		LEFT JOIN credential_commit_epochs e ON e.commit_id=c.rowid
		WHERE COALESCE(e.epoch,0)=(SELECT epoch FROM credential_scanner_state WHERE id=1)`).Scan(&out.Credentials.Commits); err != nil {
		return out, err
	}
	if out.CommitUsers, err = readQueue(ctx, p.db, "commit_user_queue", `SELECT count(*) FROM commit_user_commits WHERE owner=?1 AND name=?2`); err != nil {
		return out, err
	}
	if err := p.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM commit_user_commits),(SELECT count(*) FROM commit_user_pushes WHERE complete=0)`).
		Scan(&out.CommitUsers.Commits, &out.PushesQueued); err != nil {
		return out, err
	}

	select {
	case <-p.refIndexDone:
	default:
		out.RefDates.Running = p.refIndexDone != nil
	}
	if err := p.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM ref_tip_dates),(SELECT count(*) FROM ref_changes c
		LEFT JOIN ref_observations o USING(owner,name,ref_name,old_sha,new_sha)
		LEFT JOIN ref_tip_dates g ON g.owner=c.owner AND g.name=c.name AND g.sha=c.new_sha
		WHERE c.new_sha<>'' AND o.detected_at IS NULL AND g.sha IS NULL)`).Scan(&out.RefDates.Indexed, &out.RefDates.Unresolved); err != nil {
		return out, err
	}

	var last sql.NullString
	if err := p.db.QueryRowContext(ctx, `SELECT max(cursor),count(*),COALESCE(sum(cursor>=?),0) FROM poll_cursors WHERE feed>='friend-check:' AND feed<'friend-check;'`,
		now.Add(-24*time.Hour).Format(time.RFC3339)).Scan(&last, &out.FriendChecks.Checked, &out.FriendChecks.CheckedDay); err != nil {
		return out, err
	}
	out.FriendChecks.Last = last.String
	return out, nil
}

// readQueue summarizes one background job queue. progress counts the commits
// already processed for a running repository (?1 owner, ?2 name).
func readQueue(ctx context.Context, db *sql.DB, table, progress string) (workerQueue, error) {
	q := workerQueue{Active: []workerRepository{}, Errors: []statCount{}}
	err := eachRow(ctx, db, `SELECT state,count(*) FROM `+table+` GROUP BY state`, nil, func(rows *sql.Rows) error {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return err
		}
		switch state {
		case "pending":
			q.Pending = n
		case "running":
			q.Running = n
		case "failed":
			q.Failed = n
		case "completed":
			q.Completed = n
		}
		return nil
	})
	if err != nil {
		return q, err
	}
	err = eachRow(ctx, db, `SELECT error,count(*) FROM `+table+` WHERE state='failed' GROUP BY error ORDER BY 2 DESC,1 LIMIT 8`, nil, func(rows *sql.Rows) error {
		var c statCount
		if err := rows.Scan(&c.Label, &c.Count); err != nil {
			return err
		}
		q.Errors = append(q.Errors, c)
		return nil
	})
	if err != nil {
		return q, err
	}
	err = eachRow(ctx, db, `SELECT owner,name FROM `+table+` WHERE state='running' ORDER BY owner,name LIMIT 8`, nil, func(rows *sql.Rows) error {
		var r workerRepository
		if err := rows.Scan(&r.Owner, &r.Name); err != nil {
			return err
		}
		q.Active = append(q.Active, r)
		return nil
	})
	if err != nil {
		return q, err
	}
	for i := range q.Active {
		if err := db.QueryRowContext(ctx, progress, q.Active[i].Owner, q.Active[i].Name).Scan(&q.Active[i].Commits); err != nil {
			return q, err
		}
	}
	return q, nil
}
