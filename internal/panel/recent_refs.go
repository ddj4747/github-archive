package panel

import (
	"net/http"
	"net/url"
)

func (p *Server) recentRefChanges(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	filters := r.URL.Query()
	dates, err := parseActivityDates(filters)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p.refPage(w, r, recentRefQuery(filters, dates))
}

func recentRefQuery(filters url.Values, dates activityDates) refListing {
	index := "ref_recent_time"
	if filters.Get("repo_owner") != "" {
		index = ""
	}
	q := ` WHERE (t.source='observation' OR t.kind IN ('force_push','delete'))`
	var args []any
	for _, key := range []string{"owner", "name"} {
		if value := filters.Get("repo_" + key); value != "" {
			q += " AND c." + key + "=? COLLATE NOCASE"
			args = append(args, value)
		}
	}
	clause, args := dates.filter(refClock, args)
	return refListing{index: index, where: q + clause, timeOrder: "julianday(t.at) " + dates.direction + " NULLS LAST", args: args, needsChange: filters.Get("repo_name") != ""}
}
