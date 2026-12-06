package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func contextTestFinding(t *testing.T) CredentialFinding {
	t.Helper()
	value := fmt.Sprintf("fixture-%x", t.Name())
	return CredentialFinding{
		Path: "config.txt", Line: 2, Kind: "betterleaks:fixture-rule", Value: value,
		SourceLine:          "\tvalue = \"" + value + "\"; // original suffix  \r",
		SourceLineAvailable: true,
	}
}

func TestCredentialContextSaveRetryAndLegacyPreservation(t *testing.T) {
	s := credentialTestStore(t)
	ctx := context.Background()
	f := contextTestFinding(t)
	save := func(f CredentialFinding, complete bool) {
		t.Helper()
		if err := s.SaveCredentialCommit(ctx, "owner", "repo", "sha", []CredentialFinding{f}, complete); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want CredentialFinding, commits int) {
		t.Helper()
		p, err := s.ListCredentials("", "", "", 10, 0)
		if err != nil || p.Total != 1 || len(p.Items) != 1 || p.ScannedCommits != commits {
			t.Fatalf("query totals=%d commits=%d items=%d err=%v", p.Total, p.ScannedCommits, len(p.Items), err)
		}
		got := p.Items[0]
		if got.Value != want.Value || got.SourceLine != want.SourceLine ||
			got.SourceLineAvailable != want.SourceLineAvailable || got.SourceLineTruncated != want.SourceLineTruncated {
			t.Fatal("source context did not round-trip")
		}
	}
	save(f, false)
	check(f, 0)
	f.SourceLine, f.SourceLineTruncated = "updated partial context", true
	save(f, false)
	check(f, 0)
	legacy := f
	legacy.SourceLine, legacy.SourceLineAvailable, legacy.SourceLineTruncated = "ignored", false, false
	save(legacy, true)
	check(f, 1)
	f.SourceLine, f.SourceLineTruncated = "", false
	save(f, true)
	check(f, 1) // An available empty line is not missing context.
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_finding_context`); n != 1 {
		t.Fatalf("retry duplicated context: %d", n)
	}
}

func TestCredentialContextSchemaUpgradeAndIndependentHandle(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f := contextTestFinding(t)
	f.SourceLineAvailable = false
	if err := s.SaveCredentialCommit(ctx, "owner", "repo", "old", []CredentialFinding{f}, true); err != nil {
		t.Fatal(err)
	}
	execCredentialTest(t, s.credentials, `DROP TABLE credential_finding_context`)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Opening only the scanner sidecar must upgrade the old schema too.
	panel, err := OpenCredentialDB(root)
	if err != nil {
		t.Fatal(err)
	}
	defer panel.Close()
	for range 2 {
		if err := applyCredentialSchema(panel); err != nil {
			t.Fatal(err)
		}
	}
	p, err := QueryCredentials(panel, "", "", "", 10, 0)
	if err != nil || p.Total != 1 || len(p.Items) != 1 || p.ScannedCommits != 1 {
		t.Fatalf("old rows lost: total=%d commits=%d err=%v", p.Total, p.ScannedCommits, err)
	}
	if p.Items[0].SourceLineAvailable || p.Items[0].SourceLineTruncated || p.Items[0].SourceLine != "" {
		t.Fatal("legacy row invented source context")
	}
	s, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	assertCredentialSeparation(t, s)
	f.SourceLineAvailable = true
	if err := s.SaveCredentialCommit(ctx, "owner", "repo", "old", []CredentialFinding{f}, true); err != nil {
		t.Fatal(err)
	}
	p, err = QueryCredentials(panel, "", "", "", 10, 0)
	if err != nil || len(p.Items) != 1 || p.Items[0].SourceLine != f.SourceLine || !p.Items[0].SourceLineAvailable {
		t.Fatal("independent handle did not read newly persisted context")
	}
}

func TestCredentialContextRollbackIsAtomic(t *testing.T) {
	s := credentialTestStore(t)
	execCredentialTest(t, s.credentials, `CREATE TRIGGER reject_context BEFORE INSERT ON credential_finding_context
		WHEN NEW.source_line='reject' BEGIN SELECT RAISE(ABORT,'fixture failure'); END`)
	f := contextTestFinding(t)
	reject := f
	reject.Path, reject.SourceLine = "reject.txt", "reject"
	err := s.SaveCredentialCommit(context.Background(), "owner", "repo", "sha", []CredentialFinding{f, reject}, true)
	if err == nil {
		t.Fatal("expected context insert failure")
	}
	for _, table := range []string{"credential_findings", "credential_finding_context", "credential_finding_epochs", "credential_commits", "credential_commit_epochs"} {
		if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM `+table); n != 0 {
			t.Fatalf("context failure leaked rows into %s", table)
		}
	}
}

func TestCredentialContextEpochFence(t *testing.T) {
	s := credentialTestStore(t)
	ctx := context.Background()
	if err := s.EnqueueCredentials(ctx, "owner", "repo"); err != nil {
		t.Fatal(err)
	}
	old := claimCredential(t, s, time.Now())
	f := contextTestFinding(t)
	if err := s.SaveCredentialJobCommit(ctx, old, "sha", []CredentialFinding{f}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestCredentialRescan(ctx); err != nil {
		t.Fatal(err)
	}
	stale := f
	stale.SourceLine = "stale overwrite"
	for _, sha := range []string{"sha", "stale"} {
		if err := s.SaveCredentialJobCommit(ctx, old, sha, []CredentialFinding{stale}, true); !errors.Is(err, ErrCredentialScanSuperseded) {
			t.Fatalf("stale worker save: %v", err)
		}
	}
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_finding_context`); n != 1 {
		t.Fatal("stale worker inserted context")
	}
	p, err := QueryCredentialFindings(ctx, s.credentials, "", "", "", 10, 0, true, true)
	if err != nil || len(p.Items) != 1 || p.Items[0].SourceLine != f.SourceLine ||
		!p.Items[0].Suppressed || p.Items[0].SuppressionReason != "superseded_scan" {
		t.Fatal("stale worker changed archived context or lost suppression")
	}
}

func TestCredentialContextGroupedExactSampleAndPaging(t *testing.T) {
	s := credentialTestStore(t)
	ctx := context.Background()
	f := contextTestFinding(t)
	// Insert in reverse SHA order, with a different context for each commit.
	for _, sha := range []string{"c", "b", "a"} {
		f.SourceLine = "line from " + sha
		f.SourceLineTruncated = sha == "b"
		f.SourceLineAvailable = sha != "a"
		if err := s.SaveCredentialCommit(ctx, "owner", "repo", sha, []CredentialFinding{f}, true); err != nil {
			t.Fatal(err)
		}
	}
	query := func(search string, limit, offset int, grouped bool) CredentialPage {
		t.Helper()
		p, err := QueryCredentialFindings(ctx, s.credentials, "OWNER", "REPO", search, limit, offset, grouped, false)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := query("", 10, 0, true)
	if p.Total != 1 || len(p.Items) != 1 || p.Items[0].SHA != "a" || p.Items[0].Occurrences != 3 ||
		p.Items[0].SourceLineAvailable || p.Items[0].SourceLine != "" || p.Items[0].SourceLineTruncated {
		t.Fatal("grouped query borrowed context from a different SHA")
	}
	f.SourceLine, f.SourceLineAvailable, f.SourceLineTruncated = "line from a", true, false
	if err := s.SaveCredentialCommit(ctx, "owner", "repo", "a", []CredentialFinding{f}, true); err != nil {
		t.Fatal(err)
	}
	p = query("", 10, 0, true)
	if p.Items[0].SourceLine != f.SourceLine || !p.Items[0].SourceLineAvailable {
		t.Fatal("grouped query did not select exact SHA context")
	}
	p = query("", 1, 1, false)
	if p.Total != 3 || len(p.Items) != 1 || p.Items[0].SHA != "b" || p.Items[0].SourceLine != "line from b" || !p.Items[0].SourceLineTruncated {
		t.Fatal("ungrouped paging lost exact SHA context")
	}
	p = query(f.Value, 10, 0, true)
	if p.Total != 1 || p.Items[0].Occurrences != 3 || p.Items[0].SourceLine != f.SourceLine {
		t.Fatal("search changed grouped context")
	}
}

func TestCredentialContextSuppressedFindings(t *testing.T) {
	s := credentialTestStore(t)
	ctx := context.Background()
	f := contextTestFinding(t)
	f.Kind, f.Value = "secret_assignment", "true"
	if err := s.SaveCredentialCommit(ctx, "owner", "repo", "sha", []CredentialFinding{f}, true); err != nil {
		t.Fatal(err)
	}
	for _, grouped := range []bool{false, true} {
		for _, include := range []bool{false, true} {
			p, err := QueryCredentialFindings(ctx, s.credentials, "", "", "", 10, 0, grouped, include)
			if err != nil || p.Suppressed != 1 {
				t.Fatalf("suppressed count=%d err=%v", p.Suppressed, err)
			}
			if !include {
				if p.Total != 0 || len(p.Items) != 0 {
					t.Fatal("suppressed context escaped filtering")
				}
			} else if p.Total != 1 || len(p.Items) != 1 || !p.Items[0].Suppressed ||
				p.Items[0].SourceLine != f.SourceLine || !p.Items[0].SourceLineAvailable {
				t.Fatal("suppressed finding lost context")
			}
		}
	}
}

func TestCredentialContextBoundsAndUTF8(t *testing.T) {
	for _, tt := range []struct {
		name, line, want string
		partial          bool
		wantPartial      bool
	}{
		{name: "exact limit", line: strings.Repeat("x", 64<<10), want: strings.Repeat("x", 64<<10)},
		{name: "oversized", line: strings.Repeat("x", 1<<20), want: strings.Repeat("x", 64<<10), wantPartial: true},
		{name: "rune boundary", line: strings.Repeat("x", (64<<10)-1) + "界suffix", want: strings.Repeat("x", (64<<10)-1), wantPartial: true},
		{name: "invalid UTF8", line: "before\xffafter", want: "before\uFFFDafter"},
		{name: "sanitized expansion", line: strings.Repeat("\xffx", 32<<10), want: strings.Repeat("\uFFFDx", 16<<10), wantPartial: true},
		{name: "already partial", line: "partial", want: "partial", partial: true, wantPartial: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := credentialTestStore(t)
			f := contextTestFinding(t)
			f.SourceLine, f.SourceLineTruncated = tt.line, tt.partial
			if err := s.SaveCredentialCommit(context.Background(), "owner", "repo", "sha", []CredentialFinding{f}, true); err != nil {
				t.Fatal(err)
			}
			p, err := s.ListCredentials("", "", "", 10, 0)
			if err != nil || len(p.Items) != 1 {
				t.Fatalf("context query failed: %v", err)
			}
			got := p.Items[0]
			if !got.SourceLineAvailable || got.SourceLineTruncated != tt.wantPartial || got.SourceLine != tt.want ||
				len(got.SourceLine) > 64<<10 || !utf8.ValidString(got.SourceLine) || got.Value != f.Value {
				t.Fatal("context bound, UTF-8, partial flag, or raw value mismatch")
			}
		})
	}
}
