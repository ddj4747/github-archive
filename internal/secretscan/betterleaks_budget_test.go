package secretscan

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestBetterleaksPatchBudget(t *testing.T) {
	useFakeScanner(t, "clean")
	_, mirror, _ := testMirror(t)
	blob := testBlob(t, mirror, []byte(strings.Repeat("x", 256)+"\n"))
	sha := testCommit(t, mirror, "100644 blob "+blob+"\tfixture.txt\x00", "")
	engine, err := newBetterleaksEngine(context.Background(), mirror)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	if err := engine.checkPatchBudget(context.Background(), sha, 16<<10); err != nil {
		t.Fatal("ordinary patch was rejected")
	}
	if err := engine.checkPatchBudget(context.Background(), sha, 64); !errors.Is(err, errUnsupported) {
		t.Fatal("oversized patch was not bounded before external scanning")
	}
	if err := engine.checkPatchBudget(context.Background(), strings.Repeat("f", 40), 16<<10); err == nil {
		t.Fatal("unreadable commit passed the preflight")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := engine.checkPatchBudget(ctx, sha, 16<<10); err == nil {
		t.Fatal("cancelled preflight succeeded")
	}
}
