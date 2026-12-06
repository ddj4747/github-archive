package secretscan

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"githubarchive/internal/model"
	"githubarchive/internal/store"
)

// Run owns two workers until cancellation, and waits for every Git child before
// returning. The caller must not close the Store until Run has returned.
// One collector per archive is required, as with the poll scheduler.
func Run(ctx context.Context, root string, db *store.Store, repos []model.Repository) error {
	// Legacy full-tree markers cannot satisfy the curated diff-scan policy.
	// Store records durable, idempotent rescan intent and keeps old raw rows.
	if err := db.PrepareCredentialScanner(ctx, scannerPolicy); err != nil {
		return err
	}
	if err := db.RecoverCredentialJobs(ctx); err != nil {
		return err
	}
	for _, repo := range repos {
		if err := db.EnqueueCredentials(ctx, repo.Owner, repo.Name); err != nil {
			return err
		}
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			worker(ctx, root, db)
		}()
	}
	wg.Wait()
	return nil
}

func pause(ctx context.Context) bool {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func worker(ctx context.Context, root string, db *store.Store) {
	for ctx.Err() == nil {
		j, ok, err := db.ClaimCredentials(ctx, time.Now())
		if err != nil || !ok {
			if !pause(ctx) {
				return
			}
			continue
		}
		failure := scanRepository(ctx, root, db, j)
		if ctx.Err() != nil {
			failure = "cancelled"
		}
		for {
			// A cancelled worker still durably releases its claim, without
			// allowing a failed DB write to block shutdown indefinitely.
			finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			err = db.FinishCredentials(finishCtx, j, failure, time.Now())
			cancel()
			if err == nil || errors.Is(err, store.ErrCredentialScanSuperseded) || !pause(ctx) {
				break
			}
		}
	}
}

func validSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// reader never uses a shell, textconv, filters, a worktree, remote commands, or
// credentials. Disable lazy fetching even in an accidentally partial mirror.
func reader(ctx context.Context, mirror string, args ...string) *exec.Cmd {
	prefix := []string{"--no-replace-objects", "-c", "protocol.allow=never", "--git-dir=" + mirror}
	cmd := exec.CommandContext(ctx, "git", append(prefix, args...)...)
	for _, env := range os.Environ() {
		key, _, _ := strings.Cut(env, "=")
		if !strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			cmd.Env = append(cmd.Env, env)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0")
	cmd.Stderr = io.Discard // diagnostics may include untrusted source/path data
	cmd.WaitDelay = time.Second
	return cmd
}

// API/config spelling can differ on a case-sensitive filesystem even though
// repository identities are case insensitive. Read directory entries in pages.
func caseDirectory(parent, name string) (string, error) {
	exact := filepath.Join(parent, name)
	if info, err := os.Stat(exact); err == nil && info.IsDir() {
		return exact, nil
	}
	dir, err := os.Open(parent)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	for {
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			if entry.IsDir() && strings.EqualFold(entry.Name(), name) {
				return filepath.Join(parent, entry.Name()), nil
			}
		}
		if err != nil {
			return "", err
		}
	}
}

func scanRepository(ctx context.Context, root string, db *store.Store, j store.CredentialJob) string {
	repo := model.Repository{Owner: j.Owner, Name: j.Name}
	mirror, err := repo.MirrorPath(root)
	if err != nil {
		return "invalid_repository"
	}
	if info, err := os.Stat(mirror); err != nil || !info.IsDir() {
		ownerDir, err := caseDirectory(filepath.Join(root, "repos"), j.Owner)
		if err != nil {
			return "mirror_unavailable"
		}
		repoDir, err := caseDirectory(ownerDir, j.Name)
		if err != nil {
			return "mirror_unavailable"
		}
		mirror = filepath.Join(repoDir, "mirror.git")
		if info, err := os.Stat(mirror); err != nil || !info.IsDir() {
			return "mirror_unavailable"
		}
	}
	// No unbounded history/output buffers. Large histories can make progress
	// across retries because each fully scanned commit is saved immediately.
	passCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	engine, err := newBetterleaksEngine(passCtx, mirror)
	if err != nil {
		var failure engineError
		if errors.As(err, &failure) {
			return string(failure)
		}
		return "cancelled"
	}
	defer engine.Close()
	failure := ""
	visit := func(sha string) error {
		if !validSHA(sha) {
			return errors.New("invalid object id")
		}
		done, err := db.CredentialJobCommitScanned(passCtx, j, sha)
		if err != nil || done {
			return err
		}
		if err := engine.checkPatchBudget(passCtx, sha, maxCommitBytes); err != nil {
			failure = "git_read_failed"
			if errors.Is(err, errUnsupported) {
				failure = "unsupported_or_oversized"
			}
			// Other retained commits can still make durable progress.
			return passCtx.Err()
		}
		findings, complete, scanErr := engine.scan(passCtx, sha)
		if err := db.SaveCredentialJobCommit(passCtx, j, sha, findings, complete); err != nil {
			return err
		}
		if scanErr != nil {
			var engineFailure engineError
			if errors.As(scanErr, &engineFailure) {
				failure = string(engineFailure)
			} else {
				failure = "betterleaks_scan_failed"
			}
			// A broken engine/report must not mark other commits complete.
			// Previously saved commits remain durable for the next retry.
			return scanErr
		}
		return passCtx.Err()
	}
	rootsFailure := ""
	err = walkCommits(passCtx, mirror, func(inputCtx context.Context, w io.Writer) error {
		var err error
		rootsFailure, err = feedRoots(inputCtx, mirror, db, j, w)
		return err
	}, visit)
	if err != nil {
		if errors.Is(err, store.ErrCredentialScanSuperseded) {
			return "cancelled"
		}
		if failure != "" {
			return failure
		}
		return "git_read_failed"
	}
	if failure == "" {
		failure = rootsFailure
	}
	if passCtx.Err() != nil {
		return "git_read_failed"
	}
	return failure
}

// feedRoots includes saved tips even when an old archive lacks keep refs. Feed
// all roots into one rev-list traversal so Git deduplicates shared ancestry.
// Checking roots first lets missing objects report a failure without preventing
// the retained refs/other valid roots from making progress.
func feedRoots(ctx context.Context, mirror string, db *store.Store, j store.CredentialJob, w io.Writer) (string, error) {
	check := reader(ctx, mirror, "cat-file", "--batch-check")
	in, err := check.StdinPipe()
	if err != nil {
		return "", err
	}
	out, err := check.StdoutPipe()
	if err != nil {
		in.Close()
		return "", err
	}
	if err := check.Start(); err != nil {
		in.Close()
		out.Close()
		return "", err
	}
	defer func() {
		in.Close()
		out.Close()
		_ = check.Process.Kill()
		_ = check.Wait()
	}()
	br := bufio.NewReaderSize(out, 4096)
	after, failure := "", ""
	for ctx.Err() == nil {
		roots, err := db.CredentialRoots(ctx, j.Owner, j.Name, after)
		if err != nil {
			return failure, err
		}
		if len(roots) == 0 {
			return failure, nil
		}
		for _, sha := range roots {
			if !validSHA(sha) {
				failure = "unsupported_or_oversized"
				continue
			}
			if _, err := io.WriteString(in, sha+"^{commit}\n"); err != nil {
				return failure, err
			}
			header, err := br.ReadSlice('\n')
			if err != nil {
				return failure, err
			}
			h := strings.Fields(string(header))
			if len(h) != 3 || !validSHA(h[0]) || h[1] != "commit" {
				if failure == "" {
					failure = "git_read_failed"
				}
				continue
			}
			if _, err := io.WriteString(w, h[0]+"\n"); err != nil {
				return failure, err
			}
		}
		after = roots[len(roots)-1]
	}
	return failure, ctx.Err()
}

func walkCommits(ctx context.Context, mirror string, feed func(context.Context, io.Writer) error, visit func(string) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := reader(ctx, mirror, "rev-list", "--all", "--stdin")
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return err
	}
	defer out.Close()
	inputDone := make(chan error, 1)
	go func() {
		err := feed(ctx, in)
		in.Close()
		inputDone <- err
	}()
	s := bufio.NewScanner(out)
	s.Buffer(make([]byte, 128), 256)
	for s.Scan() {
		if err = visit(s.Text()); err != nil {
			break
		}
	}
	if err == nil {
		err = s.Err()
	}
	if err != nil {
		cancel()
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	cancel()
	inputErr := <-inputDone
	if err != nil {
		return err
	}
	if inputErr != nil {
		return inputErr
	}
	return waitErr
}

func splitNUL(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, 0); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) != 0 {
		return 0, nil, errors.New("truncated tree record")
	}
	return 0, nil, nil
}

// scanCommit is the legacy compatibility helper, not the production engine.
// It bounds a whole tree's bytes, entries, findings, and wall time.
// Symlinks are scanned as link text, not followed. Gitlinks are unsupported and
// leave the commit incomplete. Binary blobs get the same ASCII signature scan.
// LFS pointers are scanned as text; external LFS payloads are unsupported.
func scanCommit(ctx context.Context, mirror, sha string) ([]store.CredentialFinding, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	tree := reader(ctx, mirror, "ls-tree", "-r", "-z", "--long", "--full-tree", sha)
	out, err := tree.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := tree.Start(); err != nil {
		out.Close()
		return nil, false, err
	}
	defer out.Close()
	treeWaited := false
	defer func() {
		if !treeWaited {
			_ = tree.Process.Kill()
			_ = tree.Wait()
		}
	}()
	blobs := reader(ctx, mirror, "cat-file", "--batch")
	blobIn, err := blobs.StdinPipe()
	if err != nil {
		return nil, false, err
	}
	blobOut, err := blobs.StdoutPipe()
	if err != nil {
		blobIn.Close()
		return nil, false, err
	}
	if err := blobs.Start(); err != nil {
		blobIn.Close()
		blobOut.Close()
		return nil, false, err
	}
	defer func() {
		blobIn.Close()
		blobOut.Close()
		_ = blobs.Process.Kill()
		_ = blobs.Wait()
	}()
	br := bufio.NewReaderSize(blobOut, 4096)
	s := bufio.NewScanner(out)
	s.Split(splitNUL)
	s.Buffer(make([]byte, 4096), 256<<10)
	findings := []store.CredentialFinding{}
	count, total, findingBytes := 0, int64(0), 0
	var partial error
	for s.Scan() {
		count++
		if count > maxEntries {
			return findings, false, errUnsupported
		}
		header, path, ok := strings.Cut(s.Text(), "\t")
		h := strings.Fields(header)
		if !ok || len(h) != 4 || path == "" || !validSHA(h[2]) {
			return findings, false, errors.New("invalid tree record")
		}
		if len(path) > 16<<10 {
			partial = errUnsupported
			continue
		}
		if h[1] != "blob" {
			partial = errUnsupported
			continue
		}
		size, err := strconv.ParseInt(h[3], 10, 64)
		if err != nil || size < 0 {
			return findings, false, errors.New("invalid blob size")
		}
		if size > maxBlobBytes || total+size > maxCommitBytes {
			partial = errUnsupported
			continue
		}
		total += size
		if _, err := io.WriteString(blobIn, h[2]+"\n"); err != nil {
			return findings, false, err
		}
		// ReadSlice is bounded by the reader's fixed buffer.
		response, err := br.ReadSlice('\n')
		if err != nil || string(response) != fmt.Sprintf("%s blob %d\n", h[2], size) {
			return findings, false, errors.New("invalid blob response")
		}
		data := make([]byte, int(size)+1)
		if _, err := io.ReadFull(br, data); err != nil || data[len(data)-1] != '\n' {
			return findings, false, errors.New("truncated blob")
		}
		data = data[:len(data)-1]
		if bytes.HasPrefix(data, []byte("version https://git-lfs.github.com/spec/v1\n")) ||
			bytes.HasPrefix(data, []byte("version https://git-lfs.github.com/spec/v1\r\n")) {
			partial = errUnsupported
		}
		found, err := Detect(path, data)
		if err != nil {
			partial = errUnsupported
		}
		for _, f := range found {
			n := len(f.Path) + len(f.Kind) + len(f.Value)
			if len(findings) >= maxFindings || findingBytes+n > maxFindingBytes {
				return findings, false, errUnsupported
			}
			findingBytes += n
			findings = append(findings, f)
		}
	}
	if err := s.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return findings, false, errUnsupported
		}
		return findings, false, err
	}
	err = tree.Wait()
	treeWaited = true
	if err != nil {
		return findings, false, err
	}
	if ctx.Err() != nil {
		return findings, false, ctx.Err()
	}
	return findings, partial == nil, partial
}
