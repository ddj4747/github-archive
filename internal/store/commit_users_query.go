package store

import (
	"context"
	"database/sql"
	"strings"
)

type CommitUserEmail struct {
	Email     string   `json:"email"`
	Names     []string `json:"names"`
	Roles     []string `json:"roles"`
	Commits   int      `json:"commits"`
	FirstSeen string   `json:"first_seen"`
	LastSeen  string   `json:"last_seen"`
}
type CommitUser struct {
	ID           string            `json:"id"`
	Login        string            `json:"login"`
	Name         string            `json:"name"`
	Kind         string            `json:"kind"`
	Names        []string          `json:"names"`
	Emails       []CommitUserEmail `json:"emails"`
	Repositories []string          `json:"repositories"`
	Commits      int               `json:"commits"`
	FirstSeen    string            `json:"first_seen"`
	LastSeen     string            `json:"last_seen"`
	Sources      []string          `json:"sources"`
}
type CommitUserPage struct {
	Items          []CommitUser          `json:"items"`
	Total          int                   `json:"total"`
	IndexedCommits int                   `json:"indexed_commits"`
	Queue          CredentialQueueCounts `json:"queue"`
}

// Exact email bytes define an identity: local-parts are not case folded.
// Empty emails group by exact name, never with a known-email identity.
// A pusher's email list describes pushed commits, not account ownership.
// Identity ids are 'identity:email:'||hex(email) or 'identity:name:'||hex(person);
// hex preserves byte order, so ordering by the raw value orders the ids.
const pusherRecords = `SELECT 'pusher:'||lower(p.login) AS id,'pusher' AS kind,lower(p.login) AS login,p.owner AS owner,p.name AS name,p.sha AS sha,
		COALESCE(e.role,'') AS role,COALESCE(e.person,'') AS person,COALESCE(e.email,'') AS email,p.at AS at,
		CASE WHEN e.source IS NULL THEN 'push' ELSE e.source END AS source
	FROM commit_user_push_links p LEFT JOIN commit_user_evidence e ON e.owner=p.owner AND e.name=p.name AND e.sha=p.sha
	WHERE p.login<>''
	UNION ALL
	SELECT 'pusher:'||lower(login),'pusher',lower(login),owner,name,'','','','',at,'push'
	FROM commit_user_pushes WHERE login<>''`

const userCommitCount = `count(DISTINCT CASE WHEN sha<>'' THEN lower(owner)||char(0)||lower(name)||char(0)||sha END)`
const userDates = `COALESCE(min(CASE WHEN at<>'' THEN strftime('%Y-%m-%dT%H:%M:%fZ',at) END),''),COALESCE(max(CASE WHEN at<>'' THEN strftime('%Y-%m-%dT%H:%M:%fZ',at) END),'')`

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func (s *Store) ListCommitUsers(ctx context.Context, search, kind string, limit, offset int) (CommitUserPage, error) {
	return QueryCommitUsers(ctx, s.db, search, kind, limit, offset)
}

func QueryCommitUsers(ctx context.Context, db *sql.DB, search, kind string, limit, offset int) (CommitUserPage, error) {
	p := CommitUserPage{Items: []CommitUser{}}
	limit = min(max(limit, 1), 200)
	offset = max(offset, 0)
	if kind == "all" {
		kind = ""
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(ctx, `SELECT commits FROM panel_totals`).Scan(&p.IndexedCommits); err != nil {
		return p, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT state,count(*) FROM commit_user_queue GROUP BY state`)
	if err != nil {
		return p, err
	}
	for rows.Next() {
		var state string
		var n int
		if err = rows.Scan(&state, &n); err != nil {
			rows.Close()
			return p, err
		}
		switch state {
		case "pending":
			p.Queue.Pending = n
		case "running":
			p.Queue.Running = n
		case "failed":
			p.Queue.Failed = n
		case "completed":
			p.Queue.Completed = n
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return p, err
	}
	// Match a complete user before paging; the detail queries below deliberately
	// do not reuse the search restriction, so aliases/emails are not lost.
	// Apply the same SQLite folding to both sides. Go's Unicode lowercasing
	// paired with SQLite's ASCII lower() would break even exact searches for
	// names containing uppercase non-ASCII letters.
	var arms []string
	var args []any
	matching := func(login string) string {
		if search == "" {
			return ""
		}
		args = append(args, search)
		return ` AND instr(lower(` + login + `' '||person||' '||email||' '||owner||'/'||name),lower(?))>0`
	}
	if kind == "" || kind == "pusher" {
		arms = append(arms, `SELECT DISTINCT id,0,login FROM (`+pusherRecords+`) WHERE 1`+matching("login||"))
	}
	if kind == "" || kind == "identity" {
		arms = append(arms,
			`SELECT 'identity:email:'||hex(email),1,email FROM (SELECT DISTINCT email FROM commit_user_evidence WHERE email<>''`+matching("")+`)`,
			`SELECT 'identity:name:'||hex(person),2,person FROM (SELECT DISTINCT person FROM commit_user_evidence WHERE email='' AND person<>''`+matching("")+`)`)
	}
	if len(arms) == 0 {
		return p, tx.Commit()
	}
	matched := `WITH matched(id,grp,value) AS (` + strings.Join(arms, " UNION ALL ") + `) `
	pageQuery := matched + `SELECT id,grp,value,count(*) OVER () FROM matched ORDER BY grp,value COLLATE BINARY LIMIT ? OFFSET ?`
	if search == "" {
		directory := " FROM commit_user_directory"
		switch kind {
		case "pusher":
			directory += " WHERE grp=0"
		case "identity":
			directory += " WHERE grp>=1"
		}
		if err = tx.QueryRowContext(ctx, "SELECT count(*)"+directory).Scan(&p.Total); err != nil {
			return p, err
		}
		pageQuery = `SELECT CASE grp WHEN 0 THEN 'pusher:'||value WHEN 1 THEN 'identity:email:'||hex(value)
		ELSE 'identity:name:'||hex(value) END,grp,value,?` + directory + ` ORDER BY grp,value LIMIT ? OFFSET ?`
		args = []any{p.Total}
	}
	rows, err = tx.QueryContext(ctx, pageQuery, append(args, limit, offset)...)
	if err != nil {
		return p, err
	}
	type chosen struct {
		id, value string
		group     int
	}
	var ids []chosen
	for rows.Next() {
		var c chosen
		if err = rows.Scan(&c.id, &c.group, &c.value, &p.Total); err != nil {
			rows.Close()
			return p, err
		}
		ids = append(ids, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return p, err
	}
	if len(ids) == 0 {
		if search != "" && offset > 0 {
			if err = tx.QueryRowContext(ctx, matched+`SELECT count(*) FROM matched`, args...).Scan(&p.Total); err != nil {
				return p, err
			}
		}
		return p, tx.Commit()
	}
	positions := make(map[string]int, len(ids))
	emails := make(map[string]map[string]int, len(ids))
	var byEmail, byName, byLogin []any
	for i, c := range ids {
		positions[c.id] = i
		emails[c.id] = map[string]int{}
		p.Items = append(p.Items, CommitUser{ID: c.id, Names: []string{}, Emails: []CommitUserEmail{}, Repositories: []string{}, Sources: []string{}})
		switch c.group {
		case 0:
			byLogin = append(byLogin, c.value)
		case 1:
			byEmail = append(byEmail, c.value)
		default:
			byName = append(byName, c.value)
		}
	}
	// Read only the chosen users' rows through the identity index. Arrays
	// intentionally retain every alias/email/repository for a chosen user.
	var parts []string
	var chosenArgs []any
	if len(byEmail) > 0 {
		parts = append(parts, `SELECT 'identity:email:'||hex(email) AS id,'identity' AS kind,'' AS login,owner,name,sha,role,person,email,at,source
			FROM commit_user_evidence WHERE email IN (`+placeholders(len(byEmail))+`)`)
		chosenArgs = append(chosenArgs, byEmail...)
	}
	if len(byName) > 0 {
		parts = append(parts, `SELECT 'identity:name:'||hex(person) AS id,'identity' AS kind,'' AS login,owner,name,sha,role,person,email,at,source
			FROM commit_user_evidence WHERE email='' AND person IN (`+placeholders(len(byName))+`)`)
		chosenArgs = append(chosenArgs, byName...)
	}
	if len(byLogin) > 0 {
		parts = append(parts, `SELECT * FROM (`+pusherRecords+`) WHERE login IN (`+placeholders(len(byLogin))+`)`)
		chosenArgs = append(chosenArgs, byLogin...)
	}
	detail := `WITH selected AS MATERIALIZED (` + strings.Join(parts, " UNION ALL ") + `)
	SELECT id,'user' AS tag,min(kind) AS value,min(login) AS extra,` + userCommitCount + ` AS n,` + userDates + ` FROM selected GROUP BY id
	UNION ALL SELECT id,'name',person,'',0,'','' FROM selected WHERE person<>'' GROUP BY id,person
	UNION ALL SELECT id,'repo',lower(owner)||'/'||lower(name),'',0,'','' FROM selected GROUP BY id,lower(owner),lower(name)
	UNION ALL SELECT id,'source',source,'',0,'','' FROM selected GROUP BY id,source
	UNION ALL SELECT id,'email',email,'',` + userCommitCount + `,` + userDates + ` FROM selected WHERE email<>'' GROUP BY id,email
	UNION ALL SELECT id,'email_name',email,person,0,'','' FROM selected WHERE email<>'' AND person<>'' GROUP BY id,email,person
	UNION ALL SELECT id,'email_role',email,role,0,'','' FROM selected WHERE email<>'' AND role<>'' GROUP BY id,email,role
	ORDER BY id,tag,value,extra`
	rows, err = tx.QueryContext(ctx, detail, chosenArgs...)
	if err != nil {
		return p, err
	}
	for rows.Next() {
		var id, tag, value, extra, first, last string
		var n int
		if err = rows.Scan(&id, &tag, &value, &extra, &n, &first, &last); err != nil {
			rows.Close()
			return p, err
		}
		u := &p.Items[positions[id]]
		switch tag {
		case "user":
			u.Kind, u.Login, u.Commits, u.FirstSeen, u.LastSeen = value, extra, n, first, last
		case "name":
			u.Names = append(u.Names, value)
		case "repo":
			u.Repositories = append(u.Repositories, value)
		case "source":
			u.Sources = append(u.Sources, value)
		case "email":
			emails[id][value] = len(u.Emails)
			u.Emails = append(u.Emails, CommitUserEmail{Email: value, Names: []string{}, Roles: []string{}, Commits: n, FirstSeen: first, LastSeen: last})
		case "email_name":
			e := &u.Emails[emails[id][value]]
			e.Names = append(e.Names, extra)
		case "email_role":
			e := &u.Emails[emails[id][value]]
			e.Roles = append(e.Roles, extra)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return p, err
	}
	for i := range p.Items {
		u := &p.Items[i]
		if u.Kind == "pusher" {
			u.Name = u.Login
		} else if len(u.Names) > 0 {
			u.Name = u.Names[0]
		}
	}
	return p, tx.Commit()
}
