package panel

import (
	"net/http"
	"strings"
	"time"

	"githubarchive/internal/store"
)

// Build the search index on the first visit to the commit-user page rather
// than on every panel start. Reading it once may take a while on slow storage.
func (p *Server) startIdentityIndex() {
	p.identityOnce.Do(func() {
		p.identityBuild.Go(func() {
			for p.identityIndex.Refresh(p.background, p.identityDB) != nil {
				select {
				case <-p.background.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
			close(p.identityReady)
		})
	})
}

func (p *Server) commitUsers(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	search := strings.TrimSpace(r.URL.Query().Get("q"))
	kind, field := r.URL.Query().Get("kind"), r.URL.Query().Get("field")
	validField := field == "" || field == "email" || field == "name" || field == "login" || field == "repository"
	if len(search) > 500 || !validField || (kind != "" && kind != "pusher" && kind != "identity") {
		http.Error(w, "invalid commit user filters", http.StatusBadRequest)
		return
	}
	limit, offset := paging(r)
	p.startIdentityIndex()
	db := p.identities
	if search != "" {
		db = p.searchDB
		select {
		case <-p.identityReady:
		case <-r.Context().Done():
			return
		case <-time.After(1500 * time.Millisecond):
			// Tell the browser to ask again instead of holding the request.
			w.Header().Set("Retry-After", "2")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			jsonReply(w, store.CommitUserPage{Items: []store.CommitUser{}, SearchBuilding: true, SearchProgress: p.identityIndex.Progress()})
			return
		}
		if err := p.identityIndex.Refresh(r.Context(), p.identityDB); err != nil {
			http.Error(w, "cannot refresh commit user search", http.StatusInternalServerError)
			return
		}
	}
	page, err := p.identityIndex.Query(r.Context(), db, store.CommitUserQuery{Search: search, Kind: kind, Field: field, Limit: limit, Offset: offset})
	if err != nil {
		http.Error(w, "cannot read commit users", http.StatusInternalServerError)
		return
	}
	page.Domains = p.identityIndex.Domains()
	jsonReply(w, page)
}
