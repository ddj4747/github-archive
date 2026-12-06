package panel

import (
	"net/http"
	"strings"

	"githubarchive/internal/model"
	"githubarchive/internal/store"
)

func (p *Server) credentials(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	values := r.URL.Query()
	owner, name, search := strings.TrimSpace(values.Get("owner")), strings.TrimSpace(values.Get("name")), strings.TrimSpace(values.Get("q"))
	if owner != "" && !model.ValidSegment(owner) || name != "" && !model.ValidSegment(name) || len(search) > 500 {
		http.Error(w, "invalid credential filters", http.StatusBadRequest)
		return
	}
	limit, offset := paging(r)
	page, err := store.QueryCredentialFindings(r.Context(), p.credentialDB, owner, name, search, limit, offset,
		values.Get("grouped") == "1", values.Get("include_suppressed") == "1")
	if err != nil {
		http.Error(w, "cannot read credential findings", http.StatusInternalServerError)
		return
	}
	jsonReply(w, page)
}
