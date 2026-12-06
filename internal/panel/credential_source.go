package panel

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"githubarchive/internal/credentialcontext"
	"githubarchive/internal/model"
)

type credentialSource struct {
	SourceLine          string `json:"source_line"`
	SourceLineAvailable bool   `json:"source_line_available"`
	SourceLineTruncated bool   `json:"source_line_truncated"`
}

// credentialSourceLine reads only a recorded finding's exact archived location.
// Values never enter query strings, diagnostics or remote requests.
func (p *Server) credentialSourceLine(w http.ResponseWriter, r *http.Request) {
	if !onlyGet(w, r) {
		return
	}
	q := r.URL.Query()
	owner, name, sha, path := q.Get("owner"), q.Get("name"), q.Get("sha"), q.Get("path")
	line, err := strconv.ParseInt(q.Get("line"), 10, 32)
	if !model.ValidSegment(owner) || !model.ValidSegment(name) || !validObjectID(sha) ||
		path == "" || len(path) > 16<<10 || !repoPath(path) || err != nil || line < 1 {
		http.Error(w, "invalid finding location", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	var source sql.NullString
	var truncated sql.NullBool
	err = p.credentialDB.QueryRowContext(r.Context(), `SELECT c.source_line,c.truncated
		FROM credential_findings f LEFT JOIN credential_finding_context c ON c.finding_id=f.rowid
		WHERE f.owner=? COLLATE NOCASE AND f.name=? COLLATE NOCASE AND f.sha=? AND f.path=? AND f.line=?
		ORDER BY c.source_line IS NOT NULL DESC,c.truncated ASC LIMIT 1`,
		owner, name, sha, path, line).Scan(&source, &truncated)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "finding not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "cannot read finding context", http.StatusInternalServerError)
		return
	}
	if source.Valid {
		jsonReply(w, credentialSource{source.String, true, truncated.Bool})
		return
	}
	mirror, commit, ok := p.targetCommit(w, r)
	if !ok {
		return
	}
	cmd := gitReader(ctx, mirror, "-c", "protocol.allow=never", "cat-file", "blob", commit+":"+path)
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=1")
	lines, err := credentialcontext.Read(ctx, cmd, []int{int(line)})
	sourceLine, exists := lines[int(line)]
	if err != nil || !exists {
		http.Error(w, "source line unavailable in retained Git objects", http.StatusNotFound)
		return
	}
	jsonReply(w, credentialSource{sourceLine.Text, true, sourceLine.Truncated})
}
