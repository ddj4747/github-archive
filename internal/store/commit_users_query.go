package store

import (
	"context"
	"database/sql"
	"fmt"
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
	// Matched lists the aliases and emails that satisfied a search.
	Matched []string `json:"matched,omitempty"`
}
type CommitUserPage struct {
	Items          []CommitUser          `json:"items"`
	Total          int                   `json:"total"`
	IndexedCommits int                   `json:"indexed_commits"`
	Queue          CredentialQueueCounts `json:"queue"`
	// A panel builds its search index in the background after it starts.
	SearchBuilding bool               `json:"search_building,omitempty"`
	SearchProgress float64            `json:"search_progress,omitempty"`
	Domains        []CommitUserDomain `json:"domains,omitempty"`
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

func (c chosenUser) id() string {
	switch c.group {
	case 0:
		return "pusher:" + c.value
	case 1:
		return fmt.Sprintf("identity:email:%X", c.value)
	default:
		return fmt.Sprintf("identity:name:%X", c.value)
	}
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func (s *Store) ListCommitUsers(ctx context.Context, search, kind string, limit, offset int) (CommitUserPage, error) {
	return QueryCommitUsers(ctx, s.db, search, kind, limit, offset)
}

// QueryCommitUsers searches through a temporary index. Long-lived callers keep
// a CommitUserIndex and call its Query method instead.
func QueryCommitUsers(ctx context.Context, db *sql.DB, search, kind string, limit, offset int) (CommitUserPage, error) {
	x := NewCommitUserIndex()
	if search != "" {
		if err := x.Refresh(ctx, db); err != nil {
			return CommitUserPage{Items: []CommitUser{}}, err
		}
	}
	return x.Query(ctx, db, CommitUserQuery{Search: search, Kind: kind, Limit: limit, Offset: offset})
}

// Query returns one page. A search covers rows seen by the last Refresh; the
// unfiltered list always reads the current directory.
func (x *CommitUserIndex) Query(ctx context.Context, db *sql.DB, q CommitUserQuery) (CommitUserPage, error) {
	p := CommitUserPage{Items: []CommitUser{}}
	q.Limit = min(max(q.Limit, 1), 200)
	q.Offset = max(q.Offset, 0)
	if q.Kind == "all" {
		q.Kind = ""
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
	var ids []chosenUser
	terms := parseSearch(q.Search)
	if len(terms) > 0 {
		ids, p.Total = x.find(terms, q)
	} else {
		directory := " FROM commit_user_directory"
		switch q.Kind {
		case "pusher":
			directory += " WHERE grp=0"
		case "identity":
			directory += " WHERE grp>=1"
		}
		if err = tx.QueryRowContext(ctx, "SELECT count(*)"+directory).Scan(&p.Total); err != nil {
			return p, err
		}
		rows, err = tx.QueryContext(ctx, `SELECT grp,value`+directory+` ORDER BY grp,value LIMIT ? OFFSET ?`, q.Limit, q.Offset)
		if err != nil {
			return p, err
		}
		for rows.Next() {
			var c chosenUser
			if err = rows.Scan(&c.group, &c.value); err != nil {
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
	}
	if len(ids) == 0 {
		return p, tx.Commit()
	}
	positions := make(map[string]int, len(ids))
	emails := make(map[string]map[string]int, len(ids))
	var byEmail, byName, byLogin []any
	for i, c := range ids {
		id := c.id()
		positions[id] = i
		emails[id] = map[string]int{}
		p.Items = append(p.Items, CommitUser{ID: id, Names: []string{}, Emails: []CommitUserEmail{}, Repositories: []string{}, Sources: []string{}})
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
		explain(u, terms, q.Field)
	}
	return p, tx.Commit()
}
