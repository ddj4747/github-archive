package commitindex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"githubarchive/internal/model"
	"githubarchive/internal/store"
)

// Run owns two workers until cancellation and joins all local Git children.
// Only the collector calls Run; opening the panel never recovers running jobs.
func Run(ctx context.Context, root string, db *store.Store, repos []model.Repository) error {
	if err := db.RecoverCommitUserJobs(ctx); err != nil {
		return err
	}
	for _, r := range repos {
		if err := db.EnqueueCommitUsers(ctx, r.Owner, r.Name); err != nil {
			return err
		}
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); worker(ctx, root, db) }()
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
		j, ok, err := db.ClaimCommitUsers(ctx, time.Now())
		if err != nil || !ok {
			if !pause(ctx) {
				return
			}
			continue
		}
		failure := indexRepository(ctx, root, db, j)
		if ctx.Err() != nil {
			failure = "cancelled"
		}
		for {
			finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			err = db.FinishCommitUsers(finishCtx, j, failure, time.Now())
			cancel()
			if err == nil || !pause(ctx) {
				break
			}
		}
	}
}

func indexRepository(ctx context.Context, root string, db *store.Store, j store.CommitUserJob) string {
	if !model.ValidSegment(j.Owner) || !model.ValidSegment(j.Name) {
		return "invalid_repository"
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	ownerDir, err := caseDirectory(filepath.Join(root, "repos"), j.Owner)
	mirror := ""
	if err == nil {
		if repoDir, e := caseDirectory(ownerDir, j.Name); e == nil {
			mirror, _ = caseDirectory(repoDir, "mirror.git")
		}
	}
	// Explicit old payload authors remain useful even without a mirror.
	failure := ""
	if err := indexPushes(ctx, mirror, db, j); err != nil {
		failure = "git_read_failed"
	}
	if mirror == "" {
		return "mirror_unavailable"
	}
	visit := func(sha string) error {
		if err := indexCommit(ctx, mirror, db, j, sha); err != nil {
			// A damaged/oversized object must not starve unrelated history.
			// Completed commits remain durable and the job retries failures.
			failure = "git_read_failed"
		}
		return ctx.Err()
	}
	missing := false
	err = walk(ctx, mirror, []string{"rev-list", "--all", "--stdin"}, func(ctx context.Context, w io.Writer) error {
		var err error
		missing, err = feedRoots(ctx, mirror, db, j, w)
		return err
	}, visit)
	if err != nil || missing || ctx.Err() != nil {
		return "git_read_failed"
	}
	return failure
}

func indexCommit(ctx context.Context, mirror string, db *store.Store, j store.CommitUserJob, sha string) error {
	done, err := db.CommitUserIndexed(ctx, j.Owner, j.Name, sha)
	if err != nil || done {
		return err
	}
	c, err := readCommit(ctx, mirror, sha)
	if err != nil {
		return err
	}
	return db.SaveCommitUserCommit(ctx, j.Owner, j.Name, c)
}

func jsonString(m map[string]json.RawMessage, key string) string {
	var s string
	_ = json.Unmarshal(m[key], &s)
	return s
}

// Decode entries independently: one malformed historical author/commit must
// not erase valid explicit evidence from the same archived event.
func parsePush(raw string) (before, head string, commits []store.CommitUserCommit, err error) {
	if len(raw) > 2<<20 {
		return "", "", nil, errors.New("oversized event")
	}
	var envelope map[string]json.RawMessage
	if err = json.Unmarshal([]byte(raw), &envelope); err != nil {
		return
	}
	var payload map[string]json.RawMessage
	if err = json.Unmarshal(envelope["payload"], &payload); err != nil {
		return
	}
	before, head = jsonString(payload, "before"), jsonString(payload, "head")
	if !validSHA(before) || strings.Trim(before, "0") == "" {
		before = ""
	}
	if !validSHA(head) || strings.Trim(head, "0") == "" {
		head = ""
	}
	var entries []json.RawMessage
	_ = json.Unmarshal(payload["commits"], &entries)
	for _, entry := range entries {
		var m map[string]json.RawMessage
		if json.Unmarshal(entry, &m) != nil {
			continue
		}
		sha := jsonString(m, "sha")
		if !validSHA(sha) {
			continue
		}
		subject, _, _ := strings.Cut(jsonString(m, "message"), "\n")
		c := store.CommitUserCommit{SHA: sha, Subject: subject}
		var author map[string]json.RawMessage
		if json.Unmarshal(m["author"], &author) == nil {
			name, email := jsonString(author, "name"), jsonString(author, "email")
			if name != "" || email != "" {
				c.Identities = []store.CommitUserIdentity{{Name: name, Email: email, Role: "author"}}
			}
		}
		commits = append(commits, c)
	}
	return
}

func indexPushes(ctx context.Context, mirror string, db *store.Store, j store.CommitUserJob) error {
	after := ""
	var failure error
	for ctx.Err() == nil {
		pushes, err := db.CommitUserPushes(ctx, j.Owner, j.Name, after)
		if err != nil {
			return err
		}
		if len(pushes) == 0 {
			return failure
		}
		for _, p := range pushes {
			var commits []store.CommitUserCommit
			p.Before, p.Head, commits, err = parsePush(p.Raw)
			if err != nil {
				failure = errors.New("malformed event")
				continue
			}
			if p.Head != "" {
				commits = append(commits, store.CommitUserCommit{SHA: p.Head})
			}
			if err := db.SaveCommitUserPush(ctx, j.Owner, j.Name, p, commits, false); err != nil {
				return err
			}
			complete := true
			for _, c := range commits {
				if mirror == "" || indexCommit(ctx, mirror, db, j, c.SHA) != nil {
					complete = false
				}
			}
			// A missing/unknown before is NOT permission to walk all head
			// ancestors as this actor's push. Only explicit SHAs/head survive.
			if p.Before != "" && p.Head != "" {
				if mirror != "" && localCommit(ctx, mirror, p.Before) && localCommit(ctx, mirror, p.Head) {
					err = walk(ctx, mirror, []string{"rev-list", p.Before + ".." + p.Head}, nil, func(sha string) error {
						if !validSHA(sha) {
							return errors.New("invalid object id")
						}
						if err := db.SaveCommitUserPush(ctx, j.Owner, j.Name, p, []store.CommitUserCommit{{SHA: sha}}, false); err != nil {
							return err
						}
						return indexCommit(ctx, mirror, db, j, sha)
					})
					if err != nil {
						complete = false
					}
				} else {
					complete = false
				}
			}
			if err := db.SaveCommitUserPush(ctx, j.Owner, j.Name, p, nil, complete); err != nil {
				return err
			}
			if !complete {
				failure = errors.New("incomplete push")
			}
		}
		after = pushes[len(pushes)-1].EventID
	}
	return ctx.Err()
}
