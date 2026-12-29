package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"

	"githubarchive/internal/config"
)

type repoTarget struct {
	Owner      string `json:"owner"`
	Name       string `json:"name"`
	Source     string `json:"source"`
	LastPolled string `json:"last_polled"`
	LastSynced string `json:"last_synced"`
	Status     string `json:"status"`
}

// Visit the three groups in display order. Most overview requests finish
// within the first group. SQLite can walk each remaining group in key order
// and stop at the lookahead row, without sorting all historical changes.
func (p *Server) targetRepositories(ctx context.Context, c config.Config, search, status string, limit, offset int) ([]repoTarget, error) {
	repos := make([]repoTarget, 0, limit+1)
	explicit := make(map[string]bool, len(c.Repositories))
	add := func(t repoTarget) {
		if status != "" && status != t.Status {
			return
		}
		if offset > 0 {
			offset--
			return
		}
		repos = append(repos, t)
	}
	for _, r := range c.Repositories {
		key := strings.ToLower(r.Owner + "/" + r.Name)
		explicit[key] = true
		if strings.Contains(key, search) {
			add(repoTarget{Owner: r.Owner, Name: r.Name, Source: "configured", Status: "configured"})
			if len(repos) > limit {
				break
			}
		}
	}
	tx, err := p.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if len(repos) <= limit && status != "configured" {
		people := make(map[string]bool, len(c.Users))
		excluded := map[string]bool{}
		for _, u := range c.Users {
			people[strings.ToLower(u.Login)] = u.DiscoverRepositories
			for _, name := range u.ExcludeRepositories {
				excluded[strings.ToLower(u.Login+"/"+name)] = true
			}
		}
		for group, q := range []string{
			`SELECT owner,name,source_login,last_polled FROM discovered_repositories
			WHERE instr(lower(owner||'/'||name),?)>0 ORDER BY owner,name`,
			`SELECT owner,name,'','' FROM panel_ref_repos a
			WHERE instr(lower(owner||'/'||name),?)>0 AND NOT EXISTS
			(SELECT 1 FROM discovered_repositories d WHERE d.owner=a.owner AND d.name=a.name)
			ORDER BY owner,name`,
		} {
			if len(repos) > limit || (group == 1 && status != "" && status != "archived") {
				break
			}
			rows, err := tx.QueryContext(ctx, q, search)
			if err != nil {
				return nil, err
			}
			for len(repos) <= limit && rows.Next() {
				var r repoTarget
				if err := rows.Scan(&r.Owner, &r.Name, &r.Source, &r.LastPolled); err != nil {
					rows.Close()
					return nil, err
				}
				if explicit[strings.ToLower(r.Owner+"/"+r.Name)] {
					continue
				}
				r.Status = "archived"
				if discover, ok := people[strings.ToLower(r.Source)]; ok {
					r.Status = "discovered"
					if !discover || excluded[strings.ToLower(r.Source+"/"+r.Name)] {
						r.Status = "paused"
					}
				}
				add(r)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return nil, err
			}
		}
	}
	feeds := make([]string, min(limit, len(repos)))
	for i := range feeds {
		feeds[i] = "refs:" + repos[i].Owner + "/" + repos[i].Name
	}
	encoded, _ := json.Marshal(feeds)
	rows, err := tx.QueryContext(ctx, `SELECT j.key,p.cursor FROM json_each(?) j CROSS JOIN poll_cursors p WHERE p.feed=j.value`, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var synced string
		if err := rows.Scan(&i, &synced); err != nil {
			return nil, err
		}
		repos[i].LastSynced = synced
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return repos, tx.Commit()
}

func (p *Server) targets(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	q := r.URL.Query()
	search := strings.ToLower(strings.TrimSpace(q.Get("q")))
	userSearch := strings.ToLower(strings.TrimSpace(q.Get("user_q")))
	status := q.Get("status")
	switch status {
	case "", "configured", "discovered", "paused", "archived":
	default:
		http.Error(w, "unknown target status", http.StatusBadRequest)
		return
	}
	if len(search) > 256 || len(userSearch) > 256 {
		http.Error(w, "target search is too long", http.StatusBadRequest)
		return
	}
	c, err := p.config.Load(p.configPath)
	if err != nil {
		http.Error(w, "cannot read configuration", http.StatusInternalServerError)
		return
	}
	limit, offset := paging(r)
	repos, err := p.targetRepositories(r.Context(), c, search, status, limit, offset)
	if err != nil {
		http.Error(w, "could not read targets", http.StatusInternalServerError)
		return
	}
	type userTarget struct {
		Login          string `json:"login"`
		Discover       bool   `json:"discover_repositories"`
		Authenticated  bool   `json:"authenticated_events"`
		AutoAdded      bool   `json:"auto_added,omitempty"`
		AutoAddedDepth int    `json:"auto_added_depth,omitempty"`
	}
	users := []userTarget{}
	userLimit, userOffset := pageBounds(q.Get("user_limit"), q.Get("user_offset"))
	for _, u := range c.Users {
		if strings.Contains(strings.ToLower(u.Login), userSearch) {
			if userOffset > 0 {
				userOffset--
				continue
			}
			users = append(users, userTarget{u.Login, u.DiscoverRepositories, u.AuthenticatedEvents, u.AutoAdded, u.AutoAddedDepth})
			if len(users) > userLimit {
				break
			}
		}
	}
	jsonReply(w, struct {
		Repositories  []repoTarget `json:"repositories"`
		Users         []userTarget `json:"users"`
		HasMore       bool         `json:"has_more"`
		UsersHaveMore bool         `json:"users_have_more"`
	}{repos[:min(limit, len(repos))], users[:min(userLimit, len(users))], len(repos) > limit, len(users) > userLimit})
}
