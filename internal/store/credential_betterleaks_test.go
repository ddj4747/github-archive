package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"githubarchive/internal/credentialrules"
)

func TestCredentialBetterleaksPolicyMigrationPreservesRawHistory(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	now := time.Now()
	if err := s.EnqueueCredentials(ctx, "owner", "repo"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCredentialCommit(ctx, "owner", "repo", "sha", []CredentialFinding{
		{Path: ".env", Line: 1, Kind: "github_token", Value: reviewPositive},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.PrepareCredentialScanner(ctx, "gitleaks:v1"); err != nil {
		t.Fatal(err)
	}
	gitleaks := claimCredential(t, s, now)
	if err := s.SaveCredentialJobCommit(ctx, gitleaks, "sha", []CredentialFinding{
		{Path: ".env", Line: 2, Kind: "gitleaks:test-rule", Value: "true"},
	}, true); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListCredentials("", "", "", 10, 0)
	if err != nil || page.Total != 1 || page.Items[0].Kind != "gitleaks:test-rule" || page.ScannedCommits != 1 {
		t.Fatalf("current Gitleaks findings were not accepted: %+v %v", page, err)
	}

	const policy = "betterleaks:1.10.1:default-v1"
	if err := s.PrepareCredentialScanner(ctx, policy); err != nil {
		t.Fatal(err)
	}
	betterleaks := claimCredential(t, s, now)
	if betterleaks.Epoch != gitleaks.Epoch+1 {
		t.Fatal("switching engines did not advance scanner epoch")
	}
	if err := s.PrepareCredentialScanner(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if scanned, err := s.CredentialJobCommitScanned(ctx, betterleaks, "sha"); err != nil || scanned {
		t.Fatalf("switching engines retained old completion marker: %v %v", scanned, err)
	}
	if err := s.SaveCredentialJobCommit(ctx, gitleaks, "stale", nil, true); !errors.Is(err, ErrCredentialScanSuperseded) {
		t.Fatalf("old engine worker was not fenced: %v", err)
	}
	if err := s.FinishCredentials(ctx, gitleaks, "", now); err != nil {
		t.Fatal(err)
	}
	page, err = s.ListCredentials("", "", "", 10, 0)
	if err != nil || page.Total != 0 || page.Suppressed != 2 || page.ScannedCommits != 0 ||
		page.Queue.Running != 1 || page.RescanEpoch != betterleaks.Epoch || page.Engine != policy {
		t.Fatalf("old engine results/completion remained active: %+v %v", page, err)
	}
	// Even a cached legacy rejection must not override a provider's low-entropy
	// finding. "true" is intentionally rejected by the old assignment rules.
	const kind = "betterleaks:provider-rule"
	if _, err := s.credentials.ExecContext(ctx, `INSERT INTO credential_reviews
		(kind,path,value,version,accepted,reason) VALUES(?,'.env','true',?,0,'legacy_rejection')`, kind, credentialrules.Version); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCredentialJobCommit(ctx, betterleaks, "sha", []CredentialFinding{
		{Path: ".env", Line: 3, Kind: kind, Value: "true"},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishCredentials(ctx, betterleaks, "", now); err != nil {
		t.Fatal(err)
	}
	for _, grouped := range []bool{false, true} {
		page, err := QueryCredentialFindings(ctx, s.credentials, "", "", "", 10, 0, grouped, false)
		if err != nil || page.Total != 1 || page.Items[0].Kind != kind || page.Items[0].Suppressed ||
			page.Items[0].SuppressionReason != "" || page.ScannedCommits != 1 || page.RescanPending {
			t.Fatalf("Betterleaks provider result suppressed, grouped=%v: %+v %v", grouped, page, err)
		}
		history, err := QueryCredentialFindings(ctx, s.credentials, "", "", "", 10, 0, grouped, true)
		if err != nil || history.Total != 3 || history.Suppressed != 2 {
			t.Fatalf("raw finding history lost, grouped=%v: %+v %v", grouped, history, err)
		}
		for _, finding := range history.Items {
			if finding.Kind != kind && (!finding.Suppressed || finding.SuppressionReason != "superseded_scan") {
				t.Fatal("superseded raw finding missing suppression annotation")
			}
		}
	}
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_findings`); n != 3 {
		t.Fatal("engine migration removed raw finding rows")
	}
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_commits`); n != 1 {
		t.Fatal("engine migration removed or duplicated raw completion rows")
	}
	for _, dryRun := range []bool{true, false} {
		stats, err := ReviewCredentialFile(ctx, filepath.Join(root, "credentials.sqlite"), dryRun)
		if err != nil || stats.Total != 3 || stats.Accepted != 1 || stats.Suppressed != 2 {
			t.Fatalf("standalone Betterleaks review, dry=%v: %+v %v", dryRun, stats, err)
		}
	}
}

func TestCredentialBetterleaksPolicyValidation(t *testing.T) {
	for _, test := range []struct {
		policy string
		valid  bool
	}{
		{"betterleaks:1.10.1:default-v1", true},
		{"betterleaks", true},
		{"gitleaks:v1", true},
		{"gitleaks", true},
		{"betterleaksx:1.10.1", false},
		{"other:1.10.1", false},
		{"betterleaks:1.10.1\nsource", false},
		{"betterleaks:../config", false},
	} {
		if got := validCredentialEngine(test.policy); got != test.valid {
			t.Errorf("policy acceptance=%v, want %v", got, test.valid)
		}
	}
}

func TestCredentialBetterleaksFixedDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name, diagnostic, want string
	}{
		{"unavailable", "betterleaks_unavailable", "betterleaks_unavailable"},
		{"incompatible", "betterleaks_incompatible", "betterleaks_incompatible"},
		{"setup", "betterleaks_setup_failed", "betterleaks_setup_failed"},
		{"scan", "betterleaks_scan_failed", "betterleaks_scan_failed"},
		{"invalid-report", "betterleaks_invalid_report", "betterleaks_invalid_report"},
		{"report-size", "betterleaks_report_too_large", "betterleaks_report_too_large"},
		{"timeout", "betterleaks_timeout", "betterleaks_timeout"},
		{"unknown-enumerant", "betterleaks_unknown", "git_read_failed"},
		{"untrusted-suffix", "betterleaks_timeout untrusted-source", "git_read_failed"},
		{"untrusted-newline", "betterleaks_timeout\nuntrusted-source", "git_read_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := credentialTestStore(t)
			ctx := context.Background()
			now := time.Now()
			if err := s.EnqueueCredentials(ctx, "owner", "repo"); err != nil {
				t.Fatal(err)
			}
			job := claimCredential(t, s, now)
			if err := s.FinishCredentials(ctx, job, test.diagnostic, now); err != nil {
				t.Fatal(err)
			}
			var diagnostic, state string
			if err := s.credentials.QueryRowContext(ctx, `SELECT error,state FROM credential_queue`).Scan(&diagnostic, &state); err != nil {
				t.Fatal(err)
			}
			if diagnostic != test.want || state != "failed" {
				t.Fatalf("diagnostic/state=%q/%q, want %q/failed", diagnostic, state, test.want)
			}
		})
	}
}
