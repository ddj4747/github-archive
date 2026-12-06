package secretscan

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"githubarchive/internal/credentialcontext"
	"githubarchive/internal/store"
)

func TestBetterleaksExactArchivedSourceContext(t *testing.T) {
	useFakeScanner(t, "fixture")
	_, mirror, _ := testMirror(t)
	want := "\t export GITHUB_KEY = \"" + fixturePAT + "\";  "
	blob := testBlob(t, mirror, []byte("# fixture\r\n"+want+"\r\n"))
	sha := testCommit(t, mirror, "100644 blob "+blob+"\tcredentials.txt\x00", "")
	engine, err := newBetterleaksEngine(context.Background(), mirror)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	found, complete, err := engine.scan(context.Background(), sha)
	if err != nil || !complete || len(found) != 1 || found[0].SourceLine != want ||
		!found[0].SourceLineAvailable || found[0].SourceLineTruncated || found[0].Value != fixturePAT {
		t.Fatal("scan did not attach the full original assignment line")
	}
	child := testCommit(t, mirror, "100644 blob "+blob+"\tcredentials.txt\x00", sha)
	found, complete, err = engine.scan(context.Background(), child)
	if err != nil || !complete || len(found) != 0 {
		t.Fatal("source context created a finding in an unchanged descendant")
	}
}

func TestBetterleaksSourceContextComponentsAndMissingLines(t *testing.T) {
	useFakeScanner(t, "clean")
	_, mirror, _ := testMirror(t)
	accessLine := "  AWS_ACCESS_KEY_ID = \"" + fixtureAWSAccess + "\" "
	secretLine := "\tAWS_SECRET_ACCESS_KEY = \"" + fixtureAWSSecret + "\"; "
	blob := testBlob(t, mirror, []byte("# fixture\n"+accessLine+"\n"+secretLine))
	sha := testCommit(t, mirror, "100644 blob "+blob+"\tservice.conf\x00", "")
	data, _ := json.Marshal([]any{map[string]any{
		"RuleID": "aws-access-token", "Secret": fixtureAWSAccess,
		"File": "service.conf", "Commit": sha, "StartLine": 2, "Match": fixtureAWSAccess,
		"ComponentSets": []any{map[string]any{"Components": []any{
			map[string]any{"RuleID": "aws-secret-access-key", "Secret": fixtureAWSSecret, "StartLine": 3},
		}}},
	}})
	found, err := parseBetterleaksReport(data, sha)
	if err != nil {
		t.Fatal(err)
	}
	if found[0].SourceLineAvailable || found[0].SourceLine != "" {
		t.Fatal("partial report Match was presented as an original source line")
	}
	found = append(found, found[0],
		store.CredentialFinding{SHA: sha, Path: "service.conf", Line: 4},
		store.CredentialFinding{SHA: sha, Path: "missing", Line: 1})
	engine, err := newBetterleaksEngine(context.Background(), mirror)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	engine.addSourceContext(context.Background(), found)
	for i, want := range []string{accessLine, secretLine, accessLine} {
		if !found[i].SourceLineAvailable || found[i].SourceLine != want || found[i].SourceLineTruncated {
			t.Fatal("component or repeated finding received incorrect source context")
		}
	}
	for _, f := range found[3:] {
		if f.SourceLineAvailable || f.SourceLineTruncated || f.SourceLine != "" {
			t.Fatal("missing source was presented as available")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	missing := []store.CredentialFinding{{SHA: sha, Path: "service.conf", Line: 2, Value: fixtureAWSAccess}}
	engine.addSourceContext(ctx, missing)
	if missing[0].SourceLineAvailable || missing[0].Value != fixtureAWSAccess {
		t.Fatal("cancelled context read changed the original finding")
	}
}

func TestBetterleaksSourceContextBudgets(t *testing.T) {
	useFakeScanner(t, "clean")
	_, mirror, _ := testMirror(t)
	line := strings.Repeat("x", credentialcontext.MaxLineBytes+1)
	blob := testBlob(t, mirror, []byte(line+"\n"))
	sha := testCommit(t, mirror, "100644 blob "+blob+"\tlarge.txt\x00", "")
	engine, err := newBetterleaksEngine(context.Background(), mirror)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	found := make([]store.CredentialFinding, 150)
	for i := range found {
		found[i] = store.CredentialFinding{SHA: sha, Path: "large.txt", Line: 1, Value: fixturePAT}
	}
	engine.addSourceContext(context.Background(), found)
	total, available := 0, 0
	for _, f := range found {
		total += len(f.SourceLine)
		if f.SourceLineAvailable {
			available++
			if !f.SourceLineTruncated || len(f.SourceLine) != credentialcontext.MaxLineBytes {
				t.Fatal("overlong source was not explicitly truncated")
			}
		}
		if f.Value != fixturePAT {
			t.Fatal("context budget changed a finding")
		}
	}
	if total != credentialcontext.MaxContextBytes || available != 128 || len(found) != 150 {
		t.Fatal("cumulative source context budget was not enforced")
	}
}

func TestBetterleaksContextUsesExactObjectWithoutFollowingLinks(t *testing.T) {
	useFakeScanner(t, "clean")
	_, mirror, _ := testMirror(t)
	firstLine := "  FIRST_KEY = \"" + fixturePAT + "\""
	secondLine := "\tSECOND_KEY = \"" + fixturePAT + "\" "
	firstBlob := testBlob(t, mirror, []byte(firstLine))
	secondBlob := testBlob(t, mirror, []byte(secondLine))
	first := testCommit(t, mirror, "100644 blob "+firstBlob+"\tsource.txt\x00", "")
	second := testCommit(t, mirror, "120000 blob "+secondBlob+"\tsource.txt\x00", first)
	testGit(t, mirror, nil, "update-ref", "refs/heads/main", second)
	engine, err := newBetterleaksEngine(context.Background(), mirror)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	found := []store.CredentialFinding{
		{SHA: first, Path: "source.txt", Line: 1},
		{SHA: second, Path: "source.txt", Line: 1},
	}
	engine.addSourceContext(context.Background(), found)
	if !found[0].SourceLineAvailable || found[0].SourceLine != firstLine ||
		!found[1].SourceLineAvailable || found[1].SourceLine != secondLine {
		t.Fatal("context used the current tip or followed symlink contents")
	}
}
