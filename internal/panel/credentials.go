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
	var unavailable, incompatible int
	if err := p.credentialDB.QueryRowContext(r.Context(), `SELECT
		COALESCE(sum(CASE WHEN error IN ('betterleaks_unavailable','gitleaks_unavailable') THEN 1 ELSE 0 END),0),
		COALESCE(sum(CASE WHEN error IN ('betterleaks_incompatible','gitleaks_incompatible') THEN 1 ELSE 0 END),0)
		FROM credential_queue WHERE state='failed'`).Scan(&unavailable, &incompatible); err != nil {
		http.Error(w, "cannot read scanner status", http.StatusInternalServerError)
		return
	}
	jsonReply(w, struct {
		store.CredentialPage
		ScannerUnavailable  int `json:"scanner_unavailable"`
		ScannerIncompatible int `json:"scanner_incompatible"`
	}{page, unavailable, incompatible})
}

// This only schedules collector work. The panel never runs Git or a scanner.
func (p *Server) rescanCredentials(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	result, err := store.RequestCredentialRescan(r.Context(), p.db, p.credentialDB)
	if err != nil {
		http.Error(w, "cannot queue credential rescan", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	jsonReply(w, result)
}
