package panel

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"githubarchive/internal/model"
	"githubarchive/internal/store"
)

type eventRow struct {
	Scope     string `json:"scope"`
	EventID   string `json:"event_id"`
	Type      string `json:"event_type"`
	Login     string `json:"login"`
	RepoOwner string `json:"repo_owner"`
	RepoName  string `json:"repo_name"`
	At        string `json:"at"`
	Raw       string `json:"raw"`
}
type refRow struct {
	Owner      string `json:"owner"`
	Name       string `json:"name"`
	RefName    string `json:"ref_name"`
	OldSHA     string `json:"old_sha"`
	NewSHA     string `json:"new_sha"`
	Kind       string `json:"kind"`
	DetectedAt string `json:"detected_at"`
	TimelineAt string `json:"timeline_at,omitempty"`
	TimeSource string `json:"time_source,omitempty"`
}

func paging(r *http.Request) (int, int) {
	return pageBounds(r.URL.Query().Get("limit"), r.URL.Query().Get("offset"))
}

func pageBounds(limit, offset string) (int, int) {
	l, _ := strconv.Atoi(limit)
	if l < 1 || l > 100 {
		l = 100
	}
	o, _ := strconv.Atoi(offset)
	if o < 0 || o > 1000000000 {
		o = 0
	}
	return l, o
}
func eventQuery(r *http.Request, summary bool) (string, []any, error) {
	values := r.URL.Query()
	dates, err := parseActivityDates(values)
	if err != nil {
		return "", nil, err
	}
	payload := "raw"
	if summary {
		payload = "''"
	}
	q := `SELECT scope,event_id,event_type,login,repo_owner,repo_name,at,` + payload + ` FROM activity_events WHERE 1=1`
	args := []any{}
	for _, column := range []string{"scope", "event_id"} {
		if v := values.Get(column); v != "" {
			q += " AND " + column + "=?"
			args = append(args, v)
		}
	}
	if v := values.Get("type"); v != "" {
		q += ` AND event_type=?`
		args = append(args, v)
	}
	for _, column := range []string{"login", "repo_owner", "repo_name"} {
		if v := values.Get(column); v != "" {
			q += " AND " + column + " = ? COLLATE NOCASE"
			args = append(args, v)
		}
	}
	if v := values.Get("q"); v != "" {
		q += ` AND (event_id LIKE ? OR login LIKE ? OR repo_owner LIKE ? OR repo_name LIKE ? OR raw LIKE ?)`
		for i := 0; i < 5; i++ {
			args = append(args, "%"+v+"%")
		}
	}
	clause, args := dates.filter("at", args)
	order := " ORDER BY julianday(at) " + dates.direction + ", event_id " + dates.direction + ", scope"
	return q + clause + order, args, nil
}

const refClock = "t.at"
const refColumns = `SELECT c.owner,c.name,c.ref_name,c.old_sha,c.new_sha,c.kind,
 CASE WHEN t.source='observation' THEN t.at ELSE '' END, COALESCE(t.at,''),t.source
 FROM ref_timeline t `
const refSelect = refColumns + "JOIN ref_changes c ON c.rowid=t.change_id"

// For global date pages, walk time first and fetch just the corresponding
// changes. Without this join order SQLite can pick the repository index and
// sort the entire archive. Repository lookups instead start with owner/name.
func timelineSelect(index string) string {
	return refColumns + "INDEXED BY " + index + " CROSS JOIN ref_changes c ON c.rowid=t.change_id"
}

const refTieOrder = "c.owner,c.name,c.ref_name,c.old_sha,c.new_sha"

type refListing struct {
	index, where, timeOrder string
	args                    []any
	needsChange             bool
}

func (q refListing) sql() string {
	from := refSelect
	if q.index != "" {
		from = timelineSelect(q.index)
	}
	return from + q.where + " ORDER BY " + q.order()
}

func (q refListing) order() string {
	if q.timeOrder == "" {
		return refTieOrder
	}
	return q.timeOrder + ", " + refTieOrder
}

func refQuery(r *http.Request) (refListing, error) {
	values := r.URL.Query()
	dates, err := parseActivityDates(values)
	if err != nil {
		return refListing{}, err
	}
	args := []any{}
	repo := strings.TrimSpace(values.Get("repository"))
	byDate := values.Get("sort") != "" || dates.from != "" || dates.before != ""
	byRepo := values.Get("owner") != "" || strings.Contains(repo, "/") || (repo == "" && strings.Contains(values.Get("name"), "/"))
	index := ""
	if byDate && !byRepo {
		index = "ref_time"
		switch values.Get("kind") {
		case "rewrites":
			index = "ref_rewrite_time"
		case "":
		default:
			index = "ref_kind_time"
		}
	}
	q := " WHERE 1=1"
	for _, key := range []string{"owner", "name", "kind"} {
		if v := values.Get(key); v != "" {
			if key == "name" && strings.Contains(v, "/") && repo == "" {
				repo = v
				continue
			}
			if key == "kind" && v == "rewrites" {
				if byRepo {
					q += ` AND c.kind IN ('force_push','delete')`
				} else {
					q += ` AND t.kind IN ('force_push','delete')`
				}
				continue
			}
			alias := "c."
			if key == "kind" && byDate && !byRepo {
				alias = "t."
			}
			q += " AND " + alias + key + `=? COLLATE NOCASE`
			args = append(args, v)
		}
	}
	if ref := values.Get("ref"); ref != "" {
		q += " AND instr(lower(c.ref_name), lower(?)) > 0"
		args = append(args, ref)
	}
	if repo != "" {
		if owner, name, qualified := strings.Cut(repo, "/"); qualified {
			q += " AND c.owner = ? COLLATE NOCASE AND c.name = ? COLLATE NOCASE"
			args = append(args, owner, name)
		} else {
			q += " AND instr(lower(c.name), lower(?)) > 0"
			args = append(args, repo)
		}
	}
	clause, args := dates.filter(refClock, args)
	if clause != "" && values.Get("include_undated") == "1" {
		// The generated conditions share a leading AND. Keep them grouped so
		// undated rows still have to match the repository, ref and kind.
		clause = " AND (" + refClock + " IS NULL OR (" + strings.TrimPrefix(clause, " AND ") + "))"
	}
	order := ""
	if byDate {
		order = "julianday(" + refClock + ") " + dates.direction + " NULLS LAST, " +
			"CASE WHEN " + refClock + " IS NULL THEN t.change_id END " + dates.direction
	}
	return refListing{index: index, where: q + clause, timeOrder: order, args: args, needsChange: byRepo || repo != "" || values.Get("name") != "" || values.Get("ref") != ""}, nil
}
func scanEvent(rows *sql.Rows) (eventRow, error) {
	var e eventRow
	err := rows.Scan(&e.Scope, &e.EventID, &e.Type, &e.Login, &e.RepoOwner, &e.RepoName, &e.At, &e.Raw)
	return e, err
}
func scanRef(rows *sql.Rows) (refRow, error) {
	var e refRow
	err := rows.Scan(&e.Owner, &e.Name, &e.RefName, &e.OldSHA, &e.NewSHA, &e.Kind, &e.DetectedAt, &e.TimelineAt, &e.TimeSource)
	return e, err
}
func (p *Server) events(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	q, a, err := eventQuery(r, r.URL.Query().Get("summary") == "1")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	l, o := paging(r)
	a = append(a, l+1, o)
	db := p.db
	if r.URL.Query().Get("q") != "" {
		db = p.searchDB
	}
	rows, err := db.QueryContext(r.Context(), q+` LIMIT ? OFFSET ?`, a...)
	if err != nil {
		http.Error(w, "archive query failed", 500)
		return
	}
	defer rows.Close()
	items := []eventRow{}
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			http.Error(w, "archive query failed", 500)
			return
		}
		items = append(items, e)
	}
	if rows.Err() != nil {
		http.Error(w, "archive query failed", 500)
		return
	}
	more := len(items) > l
	if more {
		items = items[:l]
	}
	jsonReply(w, struct {
		Items   []eventRow `json:"items"`
		HasMore bool       `json:"has_more"`
	}{items, more})
}
func (p *Server) refs(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	q, err := refQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p.refPage(w, r, q)
}

// Skip deep offsets in the narrow time index. Include one neighbor on each
// side to detect ties crossing the page. A boundary tie requires the original
// query so that the full binary ref identity decides which rows belong.
func (q refListing) pageIDs(ctx context.Context, tx *sql.Tx, limit, offset int) ([]int64, bool, error) {
	query := `SELECT t.change_id,julianday(t.at) FROM ref_timeline t INDEXED BY ` + q.index + q.where +
		" ORDER BY " + q.timeOrder + ` LIMIT ? OFFSET ?`
	ids := make([]int64, 0, limit+2)
	var prev sql.NullFloat64
	tied := false
	err := eachRow(ctx, tx, query, append(q.args, limit+2, offset-1), func(rows *sql.Rows) error {
		var id int64
		var at sql.NullFloat64
		if err := rows.Scan(&id, &at); err != nil {
			return err
		}
		if (len(ids) == 1 || len(ids) == limit+1) && prev == at {
			tied = true
		}
		ids = append(ids, id)
		prev = at
		return nil
	})
	if len(ids) <= 1 || tied || err != nil {
		return nil, tied, err
	}
	return ids[1:min(len(ids), limit+1)], false, nil
}

func (p *Server) refPage(w http.ResponseWriter, r *http.Request, q refListing) {
	l, o := paging(r)
	items, err := p.readRefPage(r.Context(), q, l+1, o)
	if err != nil {
		http.Error(w, "archive query failed", 500)
		return
	}
	jsonReply(w, struct {
		Items   []refRow `json:"items"`
		HasMore bool     `json:"has_more"`
	}{items[:min(l, len(items))], len(items) > l})
}

func (p *Server) readRefPage(ctx context.Context, q refListing, limit, offset int) ([]refRow, error) {
	query, args := q.sql()+` LIMIT ? OFFSET ?`, append(q.args[:len(q.args):len(q.args)], limit, offset)
	var db rowQuerier = p.db
	if q.needsChange && q.index != "" {
		// Substring or unqualified name filters may walk the whole timeline.
		db = p.searchDB
	}
	if offset >= 256 && q.index != "" && !q.needsChange {
		// Pin the snapshot while changing from index keys to full records.
		tx, err := p.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		db = tx
		ids, tied, err := q.pageIDs(ctx, tx, limit, offset)
		if err != nil {
			return nil, err
		}
		if !tied {
			if len(ids) == 0 {
				return []refRow{}, nil
			}
			encoded, _ := json.Marshal(ids)
			query = refSelect + ` WHERE t.change_id IN (SELECT value FROM json_each(?)) ORDER BY ` + q.order()
			args = []any{string(encoded)}
		}
	}
	items := make([]refRow, 0, limit)
	err := eachRow(ctx, db, query, args, func(rows *sql.Rows) error {
		item, err := scanRef(rows)
		if err == nil {
			items = append(items, item)
		}
		return err
	})
	return items, err
}

func csvSafe(s string) string {
	trimmed := strings.TrimLeft(s, " ")
	if trimmed != "" && strings.ContainsRune("=+-@\t\r\n", rune(trimmed[0])) {
		return "'" + s
	}
	return s
}
func (p *Server) exportEvents(w http.ResponseWriter, r *http.Request) { p.export(w, r, true) }
func (p *Server) exportRefs(w http.ResponseWriter, r *http.Request)   { p.export(w, r, false) }
func (p *Server) export(w http.ResponseWriter, r *http.Request, events bool) {
	if !onlyGet(w, r) {
		return
	}
	format := r.URL.Query().Get("format")
	if format != "csv" && format != "json" {
		http.Error(w, "format must be csv or json", 400)
		return
	}
	var q string
	var args []any
	var err error
	label := "refs"
	if events {
		q, args, err = eventQuery(r, false)
		label = "events"
	} else {
		var listing refListing
		listing, err = refQuery(r)
		q, args = listing.sql(), listing.args
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rows, err := p.exports.QueryContext(r.Context(), q, args...)
	if err != nil {
		http.Error(w, "archive query failed", 500)
		return
	}
	defer rows.Close()
	w.Header().Set("Content-Disposition", `attachment; filename="`+label+`.`+format+`"`)
	if format == "csv" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		c := csv.NewWriter(w)
		if events {
			_ = c.Write([]string{"scope", "event_id", "event_type", "login", "repo_owner", "repo_name", "at", "raw"})
		} else {
			_ = c.Write([]string{"owner", "name", "ref_name", "old_sha", "new_sha", "kind", "detected_at", "timeline_at", "time_source"})
		}
		for rows.Next() {
			var values []string
			if events {
				e, err := scanEvent(rows)
				if err != nil {
					return
				}
				values = []string{e.Scope, e.EventID, e.Type, e.Login, e.RepoOwner, e.RepoName, e.At, e.Raw}
			} else {
				e, err := scanRef(rows)
				if err != nil {
					return
				}
				values = []string{e.Owner, e.Name, e.RefName, e.OldSHA, e.NewSHA, e.Kind, e.DetectedAt, e.TimelineAt, e.TimeSource}
			}
			for i := range values {
				values[i] = csvSafe(values[i])
			}
			if c.Write(values) != nil {
				return
			}
		}
		c.Flush()
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("["))
	first := true
	enc := json.NewEncoder(w)
	for rows.Next() {
		if !first {
			_, _ = w.Write([]byte(","))
		}
		first = false
		if events {
			e, err := scanEvent(rows)
			if err != nil {
				return
			}
			if enc.Encode(e) != nil {
				return
			}
		} else {
			e, err := scanRef(rows)
			if err != nil {
				return
			}
			if enc.Encode(e) != nil {
				return
			}
		}
	}
	_, _ = w.Write([]byte("]"))
}
func (p *Server) stats(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	c, err := p.config.Load(p.configPath)
	if err != nil {
		http.Error(w, "cannot read configuration", 500)
		return
	}
	var events, refs, discovered int64
	// Probe the discovered primary key once per configured repository.
	// Keep the counters and heartbeat in the same SQLite snapshot.
	keys := make([][2]string, len(c.Repositories))
	for i, x := range c.Repositories {
		keys[i] = [2]string{x.Owner, x.Name}
	}
	encoded, _ := json.Marshal(keys)
	var lastSeen, workerState string
	err = p.db.QueryRowContext(r.Context(), `SELECT events,refs,
	 (SELECT count(*) FROM discovered_repositories) -
	 (SELECT count(*) FROM json_each(?) j CROSS JOIN discovered_repositories d
	   WHERE d.owner=json_extract(j.value,'$[0]') AND d.name=json_extract(j.value,'$[1]')),
	 COALESCE((SELECT cursor FROM poll_cursors WHERE feed=?),''),
	 COALESCE((SELECT cursor FROM poll_cursors WHERE feed=?),'')
	 FROM panel_totals WHERE id=1`, string(encoded), store.HeartbeatFeed, store.WorkerStateFeed).Scan(&events, &refs, &discovered, &lastSeen, &workerState)
	if err != nil {
		http.Error(w, "archive query failed", 500)
		return
	}
	last, parseErr := time.Parse(time.RFC3339Nano, lastSeen)
	age := time.Since(last)
	running := parseErr == nil && workerState == "running" && age >= 0 && age <= 30*time.Second
	jsonReply(w, map[string]any{"events": events, "refs": refs, "repositories": int64(len(c.Repositories)) + discovered, "users": len(c.Users), "worker_running": running, "worker_last_seen": lastSeen})
}
func (p *Server) bundle(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	repo := model.Repository{Owner: r.URL.Query().Get("owner"), Name: r.URL.Query().Get("name")}
	if _, err := repo.MirrorPath(p.root); err != nil {
		http.Error(w, "invalid repository", 400)
		return
	}
	path, err := p.mirrorDir(r)
	if err != nil {
		http.Error(w, "mirror not found", 404)
		return
	}
	cmd := gitReader(r.Context(), path, "bundle", "create", "-", "--all")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, "bundle failed", 500)
		return
	}
	if err = cmd.Start(); err != nil {
		http.Error(w, "bundle failed", 500)
		return
	}
	first := make([]byte, 512)
	n, readErr := pipe.Read(first)
	if n == 0 {
		_ = cmd.Wait()
		http.Error(w, "bundle failed", 500)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s.bundle"`, repo.Owner, repo.Name))
	_, writeErr := w.Write(first[:n])
	if readErr == nil && writeErr == nil {
		_, writeErr = io.Copy(w, pipe)
	}
	if writeErr != nil {
		_ = pipe.Close()
	}
	_ = cmd.Wait()
}
