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
const commitUserRecords = `WITH evidence AS (
	SELECT owner,name,sha,role,person,email,at,source FROM commit_user_evidence
), records AS (
	SELECT CASE WHEN email<>'' THEN 'identity:email:'||hex(email) ELSE 'identity:name:'||hex(person) END AS id,
		'identity' AS kind,'' AS login,owner,name,sha,role,person,email,at,source
	FROM evidence WHERE email<>'' OR person<>''
	UNION ALL
	SELECT 'pusher:'||lower(p.login),'pusher',lower(p.login),p.owner,p.name,p.sha,
		COALESCE(e.role,''),COALESCE(e.person,''),COALESCE(e.email,''),p.at,
		CASE WHEN e.source IS NULL THEN 'push' ELSE e.source END
	FROM commit_user_push_links p LEFT JOIN evidence e ON e.owner=p.owner AND e.name=p.name AND e.sha=p.sha
	WHERE p.login<>''
	UNION ALL
	SELECT 'pusher:'||lower(login),'pusher',lower(login),owner,name,'','','','',at,'push'
	FROM commit_user_pushes WHERE login<>''
) `

const userCommitCount = `count(DISTINCT CASE WHEN sha<>'' THEN lower(owner)||char(0)||lower(name)||char(0)||sha END)`
const userDates = `COALESCE(min(CASE WHEN at<>'' THEN strftime('%Y-%m-%dT%H:%M:%fZ',at) END),''),COALESCE(max(CASE WHEN at<>'' THEN strftime('%Y-%m-%dT%H:%M:%fZ',at) END),'')`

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
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM commit_user_commits`).Scan(&p.IndexedCommits); err != nil {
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
	matches := `SELECT DISTINCT id FROM records WHERE (?='' OR kind=?) AND (?='' OR instr(lower(login||' '||person||' '||email||' '||owner||'/'||name),lower(?))>0)`
	args := []any{kind, kind, search, search}
	if err = tx.QueryRowContext(ctx, commitUserRecords+`SELECT count(*) FROM (`+matches+`)`, args...).Scan(&p.Total); err != nil {
		return p, err
	}
	rows, err = tx.QueryContext(ctx, commitUserRecords+`SELECT id FROM (`+matches+`) ORDER BY CASE WHEN id LIKE 'pusher:%' THEN 0 ELSE 1 END,id LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return p, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return p, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return p, err
	}
	if len(ids) == 0 {
		return p, tx.Commit()
	}
	positions := make(map[string]int, len(ids))
	emails := make(map[string]map[string]int, len(ids))
	chosenArgs := make([]any, len(ids))
	for i, id := range ids {
		positions[id], chosenArgs[i] = i, id
		emails[id] = map[string]int{}
		p.Items = append(p.Items, CommitUser{ID: id, Names: []string{}, Emails: []CommitUserEmail{}, Repositories: []string{}, Sources: []string{}})
	}
	// Aggregate all chosen users in one SQL pass instead of rescanning history
	// for every email. Only distinct display values reach Go, never commit lists.
	// SQLite can spill its materialized working set to disk. Arrays intentionally
	// retain every alias/email/repository for a chosen user, as the API promises.
	detail := commitUserRecords + `, selected AS MATERIALIZED (
		SELECT * FROM records WHERE id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + `)
	)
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
