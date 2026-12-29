package panel

import (
	"net/http"
	"strings"

	"githubarchive/internal/store"
)

func (p *Server) commitUsers(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	search := strings.TrimSpace(r.URL.Query().Get("q"))
	kind := r.URL.Query().Get("kind")
	if len(search) > 500 || (kind != "" && kind != "pusher" && kind != "identity") {
		http.Error(w, "invalid commit user filters", http.StatusBadRequest)
		return
	}
	limit, offset := paging(r)
	db := p.identities
	if search != "" {
		db = p.searchDB
	}
	page, err := store.QueryCommitUsers(r.Context(), db, search, kind, limit, offset)
	if err != nil {
		http.Error(w, "cannot read commit users", http.StatusInternalServerError)
		return
	}
	jsonReply(w, page)
}
