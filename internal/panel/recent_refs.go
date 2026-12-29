package panel

import (
	"net/http"
	"net/url"
)

func (p *Server) recentRefChanges(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	limit, offset := paging(r)
	filters := r.URL.Query()
	dates, err := parseActivityDates(filters)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q, args := recentRefQuery(filters, dates)
	args = append(args, limit+1, offset)
	rows, err := p.db.QueryContext(r.Context(), q+` LIMIT ? OFFSET ?`, args...)
	if err != nil {
		http.Error(w, "could not read ref changes", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	items := []refRow{}
	for rows.Next() {
		item, err := scanRef(rows)
		if err != nil {
			http.Error(w, "could not read ref changes", http.StatusInternalServerError)
			return
		}
		items = append(items, item)
	}
	if rows.Err() != nil {
		http.Error(w, "could not read ref changes", http.StatusInternalServerError)
		return
	}
	jsonReply(w, struct {
		Items   []refRow `json:"items"`
		HasMore bool     `json:"has_more"`
	}{items[:min(limit, len(items))], len(items) > limit})
}

func recentRefQuery(filters url.Values, dates activityDates) (string, []any) {
	q := timelineSelect("ref_recent_time")
	if filters.Get("repo_owner") != "" {
		q = refSelect
	}
	q += ` WHERE (t.source='observation' OR t.kind IN ('force_push','delete'))`
	var args []any
	for _, key := range []string{"owner", "name"} {
		if value := filters.Get("repo_" + key); value != "" {
			q += " AND c." + key + "=? COLLATE NOCASE"
			args = append(args, value)
		}
	}
	clause, args := dates.filter(refClock, args)
	return q + clause + ` ORDER BY julianday(t.at) ` + dates.direction + ` NULLS LAST,` + refTieOrder, args
}
