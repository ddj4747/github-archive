// Package commitindex indexes only locally retained Git and archived events.
package commitindex

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"githubarchive/internal/store"
)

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

func reader(ctx context.Context, mirror string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-replace-objects", "-c", "protocol.allow=never", "--git-dir=" + mirror}, args...)...)
	for _, e := range os.Environ() {
		key, _, _ := strings.Cut(e, "=")
		if !strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0")
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	return cmd
}

func caseDirectory(parent, name string) (string, error) {
	exact := filepath.Join(parent, name)
	if info, err := os.Stat(exact); err == nil && info.IsDir() {
		return exact, nil
	}
	d, err := os.Open(parent)
	if err != nil {
		return "", err
	}
	defer d.Close()
	for {
		entries, err := d.ReadDir(128)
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

// boundedOutput kills and waits even when an object exceeds the metadata cap.
func boundedOutput(ctx context.Context, mirror string, args ...string) ([]byte, error) {
	return boundedInputOutput(ctx, mirror, "", args...)
}

func boundedInputOutput(ctx context.Context, mirror, input string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := reader(ctx, mirror, args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		out.Close()
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(out, (64<<10)+1))
	if readErr != nil || len(data) > 64<<10 {
		cancel()
		_ = cmd.Process.Kill()
	}
	out.Close()
	err = cmd.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if len(data) > 64<<10 {
		return nil, errors.New("oversized metadata")
	}
	return data, err
}

func localCommit(ctx context.Context, mirror, sha string) bool {
	if !validSHA(sha) {
		return false
	}
	_, err := boundedOutput(ctx, mirror, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

func readCommit(ctx context.Context, mirror, sha string) (store.CommitUserCommit, error) {
	commits, err := readCommits(ctx, mirror, []string{sha})
	if err != nil {
		return store.CommitUserCommit{}, err
	}
	return commits[0], nil
}

// --no-walk reads exactly the requested objects. Check every returned ID
// before associating identities with a commit. Keep the 64 KiB output limit
// even for a batch. The caller retries individually on bad or large pages.
func readCommits(ctx context.Context, mirror string, shas []string) ([]store.CommitUserCommit, error) {
	for _, sha := range shas {
		if !validSHA(sha) {
			return nil, errors.New("invalid object id")
		}
	}
	args := []string{"log", "--no-walk=unsorted", "--no-show-signature", "--format=%H%x00%an%x00%ae%x00%aI%x00%cn%x00%ce%x00%cI%x00%s%x00"}
	args = append(args, shas...)
	out, err := boundedOutput(ctx, mirror, append(args, "--")...)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != len(shas) {
		return nil, errors.New("missing commit metadata")
	}
	commits := make([]store.CommitUserCommit, len(shas))
	for i, line := range lines {
		fields := strings.Split(line, "\x00")
		if len(fields) != 9 || fields[0] != shas[i] || fields[8] != "" {
			return nil, errors.New("invalid metadata")
		}
		commits[i] = store.CommitUserCommit{SHA: fields[0], Subject: fields[7], Identities: []store.CommitUserIdentity{
			{Name: fields[1], Email: fields[2], Role: "author", At: fields[3]},
			{Name: fields[4], Email: fields[5], Role: "committer", At: fields[6]},
		}}
	}
	return commits, nil
}

// Verify a page of roots with one Git child, retaining annotated tags that
// peel to a commit. Never pass arbitrary archived revision syntax to Git.
func localRoots(ctx context.Context, mirror string, roots []string) ([]string, error) {
	var candidates []string
	var input strings.Builder
	for _, sha := range roots {
		if validSHA(sha) {
			candidates = append(candidates, sha)
			input.WriteString(sha + "^{commit}\n")
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	raw, err := boundedInputOutput(ctx, mirror, input.String(), "cat-file", "--batch-check=%(objecttype)")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != len(candidates) {
		return nil, errors.New("incomplete Git object check")
	}
	var valid []string
	for i, typ := range lines {
		if typ == "commit" {
			valid = append(valid, candidates[i])
		}
	}
	return valid, nil
}

// walk streams output and joins the feeder and child on every exit path.
func walk(ctx context.Context, mirror string, args []string, feed func(context.Context, io.Writer) error, visit func(string) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := reader(ctx, mirror, args...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return err
	}
	if err = cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return err
	}
	defer out.Close()
	done := make(chan error, 1)
	go func() {
		var err error
		if feed != nil {
			err = feed(ctx, in)
		}
		in.Close()
		done <- err
	}()
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 128), 256)
	for scanner.Scan() {
		if err = visit(scanner.Text()); err != nil {
			break
		}
	}
	if err == nil {
		err = scanner.Err()
	}
	if err != nil {
		cancel()
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	cancel()
	inputErr := <-done
	if err != nil {
		return err
	}
	if inputErr != nil {
		return inputErr
	}
	return waitErr
}

// feedRoots includes old/deleted tips even when no refs/keep pin exists.
func feedRoots(ctx context.Context, mirror string, db *store.Store, j store.CommitUserJob, w io.Writer) (bool, error) {
	missing := false
	for _, rootsPage := range []func(context.Context, string, string, string) ([]string, error){db.CredentialRoots, db.CommitUserRoots} {
		after := ""
		for ctx.Err() == nil {
			roots, err := rootsPage(ctx, j.Owner, j.Name, after)
			if err != nil {
				return missing, err
			}
			if len(roots) == 0 {
				break
			}
			valid, err := localRoots(ctx, mirror, roots)
			if err != nil {
				return missing, err
			}
			if len(valid) != len(roots) {
				missing = true
			}
			for _, sha := range valid {
				if _, err := io.WriteString(w, sha+"\n"); err != nil {
					return missing, err
				}
			}
			after = roots[len(roots)-1]
		}
	}
	return missing, ctx.Err()
}
