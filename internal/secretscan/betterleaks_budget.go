package secretscan

import (
	"context"
	"io"
	"time"
)

// Bound the diff supplied to the external scanner before it allocates its
// parser working set. Betterleaks' file-size skip option alone would incorrectly
// let an oversized, silently skipped commit acquire a completion marker.
// Use the same isolated object view and diff options as the real scan.
func (e *betterleaksEngine) checkPatchBudget(ctx context.Context, sha string, limit int64) error {
	if !validSHA(sha) || limit < 1 {
		return engineError("git_read_failed")
	}
	checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := reader(checkCtx, e.source, "log", "-p", "-U0", sha+"^!", "--root",
		"--diff-merges=first-parent", "--no-renames", "--no-ext-diff", "--no-textconv",
		"--no-notes", "--no-show-signature", "--no-decorate", "--no-color",
		"--format=medium", "--text", "--")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return engineError("git_read_failed")
	}
	if err := cmd.Start(); err != nil {
		out.Close()
		return engineError("git_read_failed")
	}
	n, readErr := io.Copy(io.Discard, io.LimitReader(out, limit+1))
	if n > limit || readErr != nil {
		cancel()
		_ = cmd.Process.Kill()
	}
	out.Close()
	waitErr := cmd.Wait()
	if n > limit {
		return errUnsupported
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if readErr != nil || waitErr != nil || checkCtx.Err() != nil {
		return engineError("git_read_failed")
	}
	return nil
}
