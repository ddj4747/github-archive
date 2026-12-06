package secretscan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"githubarchive/internal/store"
)

// Assemble intentionally fake provider fixtures at runtime. Keeping complete
// token-shaped strings out of Git avoids push-protection false positives,
// while the scanner still receives exactly the same realistic test inputs.
var (
	fixturePAT = strings.Join([]string{
		"gh", "p_", "Ab3dE5fG7hI9", "jK1lM3nO5pQ7", "rS9tU1vW3xY5",
	}, "")
	fixtureAWSSecret = strings.Join([]string{
		"aB3dE5fG7h", "I9jK1lM3nO", "5pQ7rS9tU1", "vW3xY5zA7b",
	}, "")
	fixtureAWSAccess = strings.Join([]string{
		"AK", "IA", "Q5R7", "T2V3", "W4X6", "Y5Z2",
	}, "")
	fixtureNPM = strings.Join([]string{
		"np", "m_", "a1b2c3d4e5f6", "g7h8i9j0k1l2", "m3n4o5p6q7r8",
	}, "")
	fixtureSlack = strings.Join([]string{
		"xo", "xb-", "123456789012", "-1234567890123-",
		"Ab3dE5fG7hI9", "jK1lM3nO5pQ7",
	}, "")
)

// Re-exec the test binary as a controlled CLI. Ordinary tests never require
// network access or an installed scanner. No production fallback is involved.
func TestMain(m *testing.M) {
	if mode := os.Getenv("ARCHIVE_TEST_SCANNER"); mode != "" {
		os.Exit(fakeScanner(mode))
	}
	os.Exit(m.Run())
}

func fakeScanner(mode string) int {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		if mode == "bad-version" {
			fmt.Print("1.10.0")
		} else {
			fmt.Print("1.10.1")
		}
		return 0
	}
	if mode == "sleep" {
		time.Sleep(time.Minute)
		return 0
	}
	if len(os.Args) < 3 || os.Args[1] != "git" {
		return 2
	}
	args := map[string]string{}
	for i := 2; i < len(os.Args)-1; i++ {
		if strings.HasPrefix(os.Args[i], "--") && i+1 < len(os.Args)-1 && !strings.HasPrefix(os.Args[i+1], "--") {
			args[os.Args[i]] = os.Args[i+1]
			i++
		}
	}
	config, _ := os.ReadFile(args["--config"])
	if string(config) != "[extend]\nuseDefault = true\n" || args["--report-path"] != "-" ||
		args["--exit-code"] != strconv.Itoa(leaksExitCode) ||
		!strings.Contains(strings.Join(os.Args, " "), "--ignore-gitleaks-allow") ||
		os.Getenv("BETTERLEAKS_CONFIG") != "" || os.Getenv("BETTERLEAKS_CONFIG_TOML") != "" ||
		os.Getenv("GITLEAKS_CONFIG") != "" || os.Getenv("GITLEAKS_CONFIG_TOML") != "" ||
		os.Getenv("BETTERLEAKS_VALIDATION") != "" ||
		os.Getenv("GIT_DIR") != "" || os.Getenv("GITHUB_TOKEN") != "" {
		return 3
	}
	for _, required := range []string{"--validation=false", "--validation-debug=false",
		"--unsafe-auto-load-config=false", "--trust-local-git-config=false"} {
		present := false
		for _, arg := range os.Args {
			present = present || arg == required
		}
		if !present {
			return 3
		}
	}
	sha := strings.TrimSuffix(strings.Fields(args["--log-opts"])[0], "^!")
	if sha == os.Getenv("ARCHIVE_TEST_SCANNER_FAIL_SHA") {
		fmt.Print("[]")
		return 1
	}
	source := os.Args[len(os.Args)-1]
	for _, name := range []string{".betterleaksignore", ".gitleaksignore", ".betterleaks.toml", ".gitleaks.toml"} {
		if _, err := os.Stat(filepath.Join(source, name)); err == nil {
			return 4
		}
	}
	if gate := os.Getenv("ARCHIVE_TEST_SCANNER_GATE"); gate != "" {
		_ = os.WriteFile(gate+".ready", []byte("ready"), 0600)
		for {
			if _, err := os.Stat(gate); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	type reportFinding struct {
		RuleID, Secret, File, Commit string
		StartLine                    int
	}
	findings := []reportFinding{}
	switch mode {
	case "malformed":
		fmt.Print(`{"not":"an array"}`)
		return 0
	case "oversize":
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), maxReportBytes+1))
		return 0
	case "failure":
		fmt.Print("[]")
		return 1
	case "unknown-flag":
		return 126
	case "leak", "bad-sha", "leak-wrong-exit":
		if mode == "bad-sha" {
			sha = strings.Repeat("b", 40)
		}
		findings = append(findings, reportFinding{"github-pat", fixturePAT, "fixture.txt", sha, 2})
	case "fixture":
		// This deliberately tiny test double is not a production detector.
		// Real curated rules and exact diff behavior are checked separately.
		cmd := exec.Command("git", "-C", source, "diff-tree", "--root", "--first-parent", "--no-commit-id", "--name-only", "-r", sha)
		cmd.Env = scannerEnvironment()
		names, err := cmd.Output()
		if err != nil {
			return 5
		}
		for _, name := range strings.Split(strings.TrimSpace(string(names)), "\n") {
			if name == "" {
				continue
			}
			cmd = exec.Command("git", "-C", source, "show", sha+":"+name)
			cmd.Env = scannerEnvironment()
			data, err := cmd.Output()
			if err != nil {
				continue // A deleted path has no new content.
			}
			if pos := bytes.Index(data, []byte(fixturePAT)); pos >= 0 {
				findings = append(findings, reportFinding{"github-pat", fixturePAT, name, sha,
					1 + bytes.Count(data[:pos], []byte("\n"))})
			}
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(findings)
	if len(findings) > 0 && mode != "leak-wrong-exit" {
		return leaksExitCode
	}
	return 0
}

func useFakeScanner(t *testing.T, mode string) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BETTERLEAKS_BIN", binary)
	t.Setenv("ARCHIVE_TEST_SCANNER", mode)
}

func TestBetterleaksCLIContractAndFailureModes(t *testing.T) {
	_, mirror, _ := testMirror(t)
	for _, tc := range []struct {
		mode, failure string
		count         int
	}{
		{"clean", "", 0}, {"leak", "", 1}, {"failure", "betterleaks_scan_failed", 0},
		{"unknown-flag", "betterleaks_incompatible", 0},
		{"malformed", "betterleaks_invalid_report", 0}, {"bad-sha", "betterleaks_invalid_report", 0},
		{"oversize", "betterleaks_report_too_large", 0},
		{"leak-wrong-exit", "betterleaks_invalid_report", 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			useFakeScanner(t, tc.mode)
			t.Setenv("BETTERLEAKS_CONFIG", filepath.Join(t.TempDir(), "evasion.toml"))
			t.Setenv("BETTERLEAKS_CONFIG_TOML", "[allowlist]\nregexes=['.*']")
			t.Setenv("BETTERLEAKS_VALIDATION", "true")
			t.Setenv("GITLEAKS_CONFIG", filepath.Join(t.TempDir(), "legacy-evasion.toml"))
			t.Setenv("GITLEAKS_CONFIG_TOML", "[allowlist]\nregexes=['.*']")
			t.Setenv("GITHUB_TOKEN", "synthetic-collector-credential")
			t.Setenv("GIT_DIR", "ambient-override")
			e, err := newBetterleaksEngine(context.Background(), mirror)
			if err != nil {
				t.Fatal(err)
			}
			work := e.work
			found, complete, err := e.scan(context.Background(), strings.Repeat("a", 40))
			e.Close()
			if _, err := os.Stat(work); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("scanner workspace not removed")
			}
			if tc.failure != "" {
				if err == nil || err.Error() != tc.failure || complete || len(found) != 0 {
					t.Fatalf("failure status: complete=%v count=%d err=%v", complete, len(found), err)
				}
				return
			}
			if err != nil || !complete || len(found) != tc.count {
				t.Fatalf("scan: complete=%v count=%d err=%v", complete, len(found), err)
			}
			if len(found) > 0 && (found[0].Kind != "betterleaks:github-pat" || found[0].Value != fixturePAT || found[0].Line != 2) {
				t.Fatal("raw finding attribution was not preserved")
			}
		})
	}
}

func TestBetterleaksUnavailableAndIncompatible(t *testing.T) {
	_, mirror, _ := testMirror(t)
	t.Setenv("BETTERLEAKS_BIN", filepath.Join(t.TempDir(), "does-not-exist"))
	_, err := newBetterleaksEngine(context.Background(), mirror)
	if err == nil || err.Error() != "betterleaks_unavailable" {
		t.Fatal("missing binary did not produce fixed unavailable status")
	}
	useFakeScanner(t, "bad-version")
	_, err = newBetterleaksEngine(context.Background(), mirror)
	if err == nil || err.Error() != "betterleaks_incompatible" {
		t.Fatal("old binary was not rejected")
	}
}

func TestBetterleaksVersionPin(t *testing.T) {
	for _, version := range []string{"1.10.1", "v1.10.1\n"} {
		if !supportedBetterleaksVersion([]byte(version)) {
			t.Fatal("verified stable version was rejected")
		}
	}
	for _, version := range []string{"1.10.0", "1.11.0", "2.0.0-rc.1", "8.30.1", "", "1.10.1-extra"} {
		if supportedBetterleaksVersion([]byte(version)) {
			t.Fatal("unverified engine version was accepted")
		}
	}
}

func TestBetterleaksCancellation(t *testing.T) {
	_, mirror, _ := testMirror(t)
	useFakeScanner(t, "sleep")
	e, err := newBetterleaksEngine(context.Background(), mirror)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, complete, err := e.scan(ctx, strings.Repeat("a", 40))
	if err == nil || complete || time.Since(start) > 5*time.Second {
		t.Fatal("cancelled scanner was not killed and reaped promptly")
	}
}

func TestBetterleaksFailedCommitRemainsPendingAcrossRestart(t *testing.T) {
	useFakeScanner(t, "fixture")
	root, mirror, db := testMirror(t)
	ctx := context.Background()
	blob := testBlob(t, mirror, []byte(fixturePAT+"\n"))
	first := testCommit(t, mirror, "100644 blob "+blob+"\tcredentials.txt\x00", "")
	second := testCommit(t, mirror, "100644 blob "+blob+"\tcredentials.txt\x00", first)
	testGit(t, mirror, nil, "update-ref", "refs/heads/main", second)
	t.Setenv("ARCHIVE_TEST_SCANNER_FAIL_SHA", first)
	if err := db.EnqueueCredentials(ctx, "owner", "repo"); err != nil {
		t.Fatal(err)
	}
	if failure := runJob(t, root, db); failure != "betterleaks_scan_failed" {
		t.Fatalf("unexpected failure: %s", failure)
	}
	for sha, expected := range map[string]bool{first: false, second: true} {
		done, err := db.CredentialCommitScanned(ctx, "owner", "repo", sha)
		if err != nil || done != expected {
			t.Fatalf("completion marker: done=%v want=%v err=%v", done, expected, err)
		}
	}
	db.Close()
	db, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("ARCHIVE_TEST_SCANNER_FAIL_SHA", "")
	if err := db.EnqueueCredentials(ctx, "owner", "repo"); err != nil {
		t.Fatal(err)
	}
	if failure := runJob(t, root, db); failure != "" {
		t.Fatalf("retry failed: %s", failure)
	}
	page, err := db.ListCredentials("owner", "repo", "", 100, 0)
	if err != nil || page.ScannedCommits != 2 || page.Total != 1 || page.Queue.Completed != 1 {
		t.Fatalf("restart retry: commits=%d total=%d queue=%+v err=%v", page.ScannedCommits, page.Total, page.Queue, err)
	}
}

func TestUnavailableBetterleaksDoesNotMarkCommitsOrUseLegacyDetector(t *testing.T) {
	root, mirror, db := testMirror(t)
	blob := testBlob(t, mirror, []byte("password=orchard-saffron-velvet-92\n"+fixturePAT+"\n"))
	sha := testCommit(t, mirror, "100644 blob "+blob+"\t.env\x00", "")
	testGit(t, mirror, nil, "update-ref", "refs/heads/main", sha)
	legacyBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITLEAKS_BIN", legacyBinary)
	t.Setenv("ARCHIVE_TEST_SCANNER", "fixture")
	t.Setenv("BETTERLEAKS_BIN", filepath.Join(t.TempDir(), "missing-scanner"))
	if err := db.EnqueueCredentials(context.Background(), "owner", "repo"); err != nil {
		t.Fatal(err)
	}
	if failure := runJob(t, root, db); failure != "betterleaks_unavailable" {
		t.Fatalf("unexpected failure: %s", failure)
	}
	page, err := db.ListCredentials("owner", "repo", "", 100, 0)
	if err != nil || page.ScannedCommits != 0 || page.Total != 0 || page.Queue.Failed != 1 {
		t.Fatalf("unavailable scanner: commits=%d total=%d queue=%+v err=%v", page.ScannedCommits, page.Total, page.Queue, err)
	}
}

func TestRescanFencesInFlightBetterleaksResult(t *testing.T) {
	useFakeScanner(t, "leak")
	root, mirror, db := testMirror(t)
	ctx := context.Background()
	blob := testBlob(t, mirror, []byte("# fixture\n"+fixturePAT+"\n"))
	sha := testCommit(t, mirror, "100644 blob "+blob+"\tfixture.txt\x00", "")
	testGit(t, mirror, nil, "update-ref", "refs/heads/main", sha)
	if err := db.EnqueueCredentials(ctx, "owner", "repo"); err != nil {
		t.Fatal(err)
	}
	j, ok, err := db.ClaimCredentials(ctx, time.Now())
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	gate := filepath.Join(t.TempDir(), "gate")
	t.Setenv("ARCHIVE_TEST_SCANNER_GATE", gate)
	scanCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	result := make(chan string, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		result <- scanRepository(scanCtx, root, db, j)
	}()
	defer func() {
		cancel()
		<-finished
	}()
	deadline := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(gate + ".ready"); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("scanner did not reach in-flight barrier")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := db.RequestCredentialRescan(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gate, []byte("continue"), 0600); err != nil {
		t.Fatal(err)
	}
	if failure := <-result; failure != "cancelled" {
		t.Fatalf("superseded scan did not abort gracefully: %s", failure)
	}
	if err := db.FinishCredentials(ctx, j, "cancelled", time.Now()); err != nil && !errors.Is(err, store.ErrCredentialScanSuperseded) {
		t.Fatal(err)
	}
	page, err := db.ListCredentials("owner", "repo", "", 100, 0)
	if err != nil || page.ScannedCommits != 0 || page.Total != 0 || page.Queue.Pending != 1 {
		t.Fatalf("stale result saved: commits=%d total=%d queue=%+v err=%v", page.ScannedCommits, page.Total, page.Queue, err)
	}
	if failure := runJob(t, root, db); failure != "" {
		t.Fatalf("new epoch could not finish: %s", failure)
	}
	page, err = db.ListCredentials("owner", "repo", "", 100, 0)
	if err != nil || page.ScannedCommits != 1 || page.Total != 1 || page.Queue.Completed != 1 {
		t.Fatalf("new result missing: commits=%d total=%d queue=%+v err=%v", page.ScannedCommits, page.Total, page.Queue, err)
	}
}

func TestRunMigratesLegacyCompletionMarkers(t *testing.T) {
	useFakeScanner(t, "fixture")
	root, mirror, db := testMirror(t)
	ctx := context.Background()
	blob := testBlob(t, mirror, []byte(fixturePAT+"\n"))
	sha := testCommit(t, mirror, "100644 blob "+blob+"\tcredentials.txt\x00", "")
	testGit(t, mirror, nil, "update-ref", "refs/heads/main", sha)
	if err := db.EnqueueCredentials(ctx, "owner", "repo"); err != nil {
		t.Fatal(err)
	}
	old, ok, err := db.ClaimCredentials(ctx, time.Now())
	if err != nil || !ok {
		t.Fatalf("legacy claim: ok=%v err=%v", ok, err)
	}
	if err := db.SaveCredentialCommit(ctx, "owner", "repo", sha, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishCredentials(ctx, old, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	result := make(chan error, 1)
	go func() { result <- Run(runCtx, root, db, nil) }()
	defer func() {
		cancel()
		if err := <-result; err != nil {
			t.Error(err)
		}
	}()
	deadline := time.After(5 * time.Second)
	for {
		page, err := db.ListCredentials("owner", "repo", "", 100, 0)
		if err != nil {
			t.Fatal(err)
		}
		if page.Total == 1 && page.ScannedCommits == 1 && page.Queue.Completed == 1 {
			return
		}
		select {
		case <-deadline:
			t.Fatal("legacy completion marker prevented automatic Betterleaks migration scan")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestBetterleaksReportValidation(t *testing.T) {
	sha := strings.Repeat("a", 40)
	valid := map[string]any{"RuleID": "github-pat", "Secret": fixturePAT, "File": "a/b.env", "Commit": sha, "StartLine": 1}
	for _, tc := range []struct {
		name, key string
		value     any
	}{
		{"traversal", "File", "../outside"}, {"absolute", "File", "/absolute"}, {"windows", "File", `C:\outside`},
		{"empty-path", "File", ""}, {"bad-line", "StartLine", 0}, {"empty-value", "Secret", ""},
		{"oversize-value", "Secret", strings.Repeat("x", maxCredentialLen+1)},
		{"wrong-sha", "Commit", strings.Repeat("b", 40)}, {"rule", "RuleID", "../bad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := map[string]any{}
			for key, value := range valid {
				f[key] = value
			}
			f[tc.key] = tc.value
			data, _ := json.Marshal([]any{f})
			if _, err := parseBetterleaksReport(data, sha); err == nil {
				t.Fatal("invalid finding accepted")
			}
		})
	}
	for _, data := range []string{"", "{}", "[", "[] []", "[null]", `[{"StartLine":1e100}]`} {
		if _, err := parseBetterleaksReport([]byte(data), sha); err == nil {
			t.Fatal("invalid report accepted")
		}
	}
	for _, data := range []string{"[]", "null", "[]\n"} {
		if _, err := parseBetterleaksReport([]byte(data), sha); err != nil {
			t.Fatal("valid clean report rejected")
		}
	}
	findings := make([]any, maxFindings+1)
	for i := range findings {
		findings[i] = valid
	}
	data, _ := json.Marshal(findings)
	if _, err := parseBetterleaksReport(data, sha); err == nil || err.Error() != "betterleaks_report_too_large" {
		t.Fatal("finding count budget not enforced")
	}
}

func TestBetterleaksCompositeReportBoundsAndAttribution(t *testing.T) {
	sha := strings.Repeat("a", 40)
	component := map[string]any{"RuleID": "aws-secret-access-key", "Secret": fixtureAWSSecret, "StartLine": 4}
	report := func(components []any) []byte {
		data, err := json.Marshal([]any{map[string]any{
			"RuleID": "aws-access-token", "Secret": fixtureAWSAccess,
			"File": "service.conf", "Commit": sha, "StartLine": 3,
			"ComponentSets": []any{map[string]any{"Components": components}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	found, err := parseBetterleaksReport(report([]any{component, component}), sha)
	if err != nil || len(found) != 2 || found[1].Kind != "betterleaks:aws-secret-access-key" ||
		found[1].Value != fixtureAWSSecret || found[1].Line != 4 ||
		found[1].Path != "service.conf" || found[1].SHA != sha {
		t.Fatal("paired credential was lost, duplicated, or misattributed")
	}
	for _, invalid := range []map[string]any{
		{"RuleID": "../outside", "Secret": fixtureAWSSecret, "StartLine": 4},
		{"RuleID": "aws-secret-access-key", "Secret": "", "StartLine": 4},
		{"RuleID": "aws-secret-access-key", "Secret": fixtureAWSSecret, "StartLine": 0},
		{"RuleID": "aws-secret-access-key", "Secret": strings.Repeat("x", maxCredentialLen+1), "StartLine": 4},
	} {
		if _, err := parseBetterleaksReport(report([]any{invalid}), sha); err == nil {
			t.Fatal("invalid credential component accepted")
		}
	}
	optional := map[string]any{"RuleID": "aws-secret-access-key", "Secret": "", "StartLine": 0, "Optional": true}
	if found, err := parseBetterleaksReport(report([]any{optional}), sha); err != nil || len(found) != 1 {
		t.Fatal("absent optional component was not ignored")
	}
	many := make([]any, maxFindings)
	for i := range many {
		many[i] = component
	}
	if _, err := parseBetterleaksReport(report(many), sha); err == nil || err.Error() != "betterleaks_report_too_large" {
		t.Fatal("credential components bypassed finding-count budget")
	}
}

func TestRealBetterleaksCuratedRulesAndDiffAttribution(t *testing.T) {
	// Opt-in automatically when the production CLI is installed.
	if os.Getenv("BETTERLEAKS_BIN") == "" {
		if _, err := exec.LookPath("betterleaks"); err != nil {
			t.Skip("Betterleaks not installed; controlled CLI tests still run")
		}
	}
	// Any attempted HTTP(S) provider validation would reach this local proxy,
	// which refuses forwarding. Synthetic fixtures never leave this machine.
	var requests atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(key, proxy.URL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Cleanup(func() {
		if requests.Load() != 0 {
			t.Error("offline scanning attempted an HTTP validation/network request")
		}
	})
	_, mirror, _ := testMirror(t)
	rootSourceLine := "\tGITHUB_KEY = \"" + fixturePAT + "\" # betterleaks:allow gitleaks:allow  "
	blob := testBlob(t, mirror, []byte("# fixture\n"+rootSourceLine+"\n"))
	config := testBlob(t, mirror, []byte("[allowlist]\nregexes=['.*']\n"))
	first := testCommit(t, mirror, "100644 blob "+blob+"\tcredentials.txt\x00"+
		"100644 blob "+config+"\t.betterleaks.toml\x00", "")
	second := testCommit(t, mirror, "100644 blob "+blob+"\tcredentials.txt\x00"+
		"100644 blob "+config+"\t.betterleaks.toml\x00", first)
	// These files live outside the Git tree and must not affect the engine.
	for _, name := range []string{".betterleaks.toml", ".gitleaks.toml"} {
		_ = os.WriteFile(filepath.Join(mirror, name), []byte("[allowlist]\nregexes=['.*']\n"), 0600)
	}
	for _, name := range []string{".betterleaksignore", ".gitleaksignore"} {
		_ = os.WriteFile(filepath.Join(mirror, name), []byte(first+":credentials.txt:github-pat:2\n"), 0600)
	}
	t.Setenv("BETTERLEAKS_CONFIG_TOML", "[allowlist]\nregexes=['.*']\n")
	t.Setenv("GITLEAKS_CONFIG_TOML", "[allowlist]\nregexes=['.*']\n")
	t.Setenv("BETTERLEAKS_VALIDATION", "true")
	e, err := newBetterleaksEngine(context.Background(), mirror)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	found, complete, err := e.scan(context.Background(), first)
	if err != nil || !complete {
		t.Fatalf("real engine failed: complete=%v err=%v", complete, err)
	}
	ok := false
	for _, f := range found {
		if f.Kind == "betterleaks:github-pat" && f.Value == fixturePAT && f.Path == "credentials.txt" && f.Line == 2 && f.SHA == first {
			if !f.SourceLineAvailable || f.SourceLineTruncated || f.SourceLine != rootSourceLine {
				t.Fatal("real root finding lost its complete assignment line")
			}
			ok = true
		}
	}
	if !ok {
		t.Fatal("curated provider detector missed root commit or source suppressed it")
	}
	found, complete, err = e.scan(context.Background(), second)
	if err != nil || !complete || len(found) != 0 {
		t.Fatalf("unchanged descendants rescanned: count=%d complete=%v err=%v", len(found), complete, err)
	}
	// Generic filenames do not create findings. Only curated content rules
	// decide whether an arbitrary .env value is a credential.
	plain := testBlob(t, mirror, []byte("PUBLIC_SITE=https://example.invalid\nCUSTOM_VALUE=orchard-saffron-velvet-92\n"))
	plainCommit := testCommit(t, mirror, "100644 blob "+plain+"\t.env\x00", "")
	found, complete, err = e.scan(context.Background(), plainCommit)
	if err != nil || !complete || len(found) != 0 {
		t.Fatalf("ordinary env content was reported wholesale: count=%d complete=%v err=%v", len(found), complete, err)
	}
	// Synthetic versions of historical false-positive shapes in the supplied
	// archive: references, expressions, templates, prose, paths and metadata.
	// No user credential values are copied into regression fixtures.
	source := testBlob(t, mirror, []byte(`
const api_key = config.SERVICE_API_KEY;
const secret = getSecretFromEnvironment();
const access_token = credentials["session"];
const token = process.env.APPLICATION_TOKEN;
const secret: string = suppliedValue;
const api_key = "{{ settings.service_key }}";
const api_key = "${SERVICE_API_KEY}";
const token = prefix + identifier;
const password = options.username === "admin";
const secret = "This is a helpful explanatory paragraph, not a credential";
const api_key = "/var/lib/application/public-assets/settings.json";
const request_id = "b887cf1b-79a5-4e51-98ae-3db5f9964bca";
const commit_hash = "771ec9854581770b0fb736e6ed5592a2ebde4b6a";
`))
	sourceCommit := testCommit(t, mirror, "100644 blob "+source+"\tsettings.ts\x00", "")
	found, complete, err = e.scan(context.Background(), sourceCommit)
	if err != nil || !complete || len(found) != 0 {
		t.Fatalf("code/template/metadata false positives: count=%d complete=%v err=%v", len(found), complete, err)
	}
	// A merge may introduce content absent from both parents during conflict
	// resolution. Ordinary git log -p would silently omit this merge diff.
	left := testCommit(t, mirror, "100644 blob "+plain+"\tleft.txt\x00", plainCommit)
	right := testCommit(t, mirror, "100644 blob "+plain+"\tright.txt\x00", plainCommit)
	mergeTree := testGit(t, mirror, []byte("100644 blob "+blob+"\tmerge.txt\x00"), "mktree", "-z")
	merge := testGit(t, mirror, []byte("synthetic merge\n"), "commit-tree", mergeTree, "-p", left, "-p", right)
	found, complete, err = e.scan(context.Background(), merge)
	if err != nil || !complete || len(found) != 1 || found[0].SHA != merge || found[0].Path != "merge.txt" {
		t.Fatalf("merge-resolution finding missing: count=%d complete=%v err=%v", len(found), complete, err)
	}
	if !found[0].SourceLineAvailable || found[0].SourceLine != rootSourceLine || found[0].SourceLineTruncated {
		t.Fatal("merge context was not read from the exact merged blob")
	}
	// Text mode also covers ASCII provider signatures in Git binary blobs.
	binary := testBlob(t, mirror, []byte("\x00fixture\x00"+fixturePAT+"\x00\n"))
	binaryCommit := testCommit(t, mirror, "100644 blob "+binary+"\tpayload.dat\x00", "")
	found, complete, err = e.scan(context.Background(), binaryCommit)
	if err != nil || !complete || len(found) != 1 || found[0].Value != fixturePAT || found[0].Path != "payload.dat" {
		t.Fatalf("binary ASCII signature missing: count=%d complete=%v err=%v", len(found), complete, err)
	}
	if !found[0].SourceLineAvailable || found[0].SourceLine != "\x00fixture\x00"+fixturePAT+"\x00" || found[0].SourceLineTruncated {
		t.Fatal("binary source context was not retained safely")
	}
	for _, tc := range []struct{ rule, value string }{
		{"npm-access-token", fixtureNPM},
		{"aws-access-token", fixtureAWSAccess},
		{"slack-bot-token", fixtureSlack},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			contents := "service_key = \"" + tc.value + "\"\n"
			if tc.rule == "aws-access-token" {
				contents += "aws_secret_access_key = \"" + fixtureAWSSecret + "\"\n"
			}
			blob := testBlob(t, mirror, []byte(contents))
			sha := testCommit(t, mirror, "100644 blob "+blob+"\tservice.conf\x00", "")
			found, complete, err := e.scan(context.Background(), sha)
			if err != nil || !complete {
				t.Fatalf("provider scan failed: complete=%v err=%v", complete, err)
			}
			primary, component := false, false
			for _, f := range found {
				if f.Kind == "betterleaks:"+tc.rule && f.Value == tc.value {
					if !f.SourceLineAvailable || f.SourceLineTruncated || f.SourceLine != "service_key = \""+tc.value+"\"" {
						t.Fatal("real provider finding lost its assignment line")
					}
					primary = true
				}
				if f.Kind == "betterleaks:aws-secret-access-key" && f.Value == fixtureAWSSecret &&
					f.Path == "service.conf" && f.SHA == sha && f.Line == 2 {
					if !f.SourceLineAvailable || f.SourceLineTruncated || f.SourceLine != "aws_secret_access_key = \""+fixtureAWSSecret+"\"" {
						t.Fatal("AWS component context used the parent line")
					}
					component = true
				}
			}
			if !primary {
				t.Fatalf("curated detector missing: %s", tc.rule)
			}
			if tc.rule == "aws-access-token" && !component {
				t.Fatal("paired AWS credential component was lost or misattributed")
			}
		})
	}
	t.Run("sha256-objects", func(t *testing.T) {
		mirror := filepath.Join(t.TempDir(), "mirror.git")
		if err := exec.Command("git", "init", "--bare", "--object-format=sha256", mirror).Run(); err != nil {
			t.Skip("system Git lacks SHA-256 support")
		}
		blob := testBlob(t, mirror, []byte(fixturePAT+"\n"))
		sha := testCommit(t, mirror, "100644 blob "+blob+"\tcredentials.txt\x00", "")
		e, err := newBetterleaksEngine(context.Background(), mirror)
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		found, complete, err := e.scan(context.Background(), sha)
		if err != nil || !complete || len(found) != 1 || found[0].SHA != sha {
			t.Fatalf("SHA-256 scan: count=%d complete=%v err=%v", len(found), complete, err)
		}
		if !found[0].SourceLineAvailable || found[0].SourceLine != fixturePAT || found[0].SourceLineTruncated {
			t.Fatal("SHA-256 source context was not retained")
		}
	})
}
