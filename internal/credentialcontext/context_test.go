package credentialcontext

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestMain(m *testing.M) {
	switch os.Getenv("ARCHIVE_CONTEXT_HELPER") {
	case "data":
		data, _ := base64.StdEncoding.DecodeString(os.Getenv("ARCHIVE_CONTEXT_DATA"))
		_, _ = os.Stdout.Write(data)
		os.Exit(0)
	case "wait":
		time.Sleep(time.Minute)
		os.Exit(0)
	case "large":
		chunk := bytes.Repeat([]byte("x"), 4096)
		for i := int64(0); i <= MaxReadBytes/4096; i++ {
			_, _ = os.Stdout.Write(chunk)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func helper(t *testing.T, mode, data string) *exec.Cmd {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary)
	cmd.Env = append(os.Environ(), "ARCHIVE_CONTEXT_HELPER="+mode,
		"ARCHIVE_CONTEXT_DATA="+base64.StdEncoding.EncodeToString([]byte(data)))
	return cmd
}

func TestReadExactLines(t *testing.T) {
	data := "\t export SERVICE_KEY = \"synthetic value\";  \r\n\nlast\r"
	cmd := helper(t, "data", data)
	got, err := Read(context.Background(), cmd, []int{3, 1, 2, 1, 4, 0, -1})
	if err != nil {
		t.Fatal(err)
	}
	for n, want := range map[int]string{1: "\t export SERVICE_KEY = \"synthetic value\";  ", 2: "", 3: "last\r"} {
		line, ok := got[n]
		if !ok || line.Text != want || line.Truncated {
			t.Fatalf("line %d was not preserved", n)
		}
	}
	if len(got) != 3 || cmd.ProcessState == nil {
		t.Fatal("missing line synthesized or command not reaped")
	}
	for _, data := range []string{"", "\n", "a\n", "a", "a\r\n"} {
		got, err := Read(context.Background(), helper(t, "data", data), []int{1, 2})
		if err != nil {
			t.Fatal(err)
		}
		want := 1
		if data == "" {
			want = 0
		}
		if len(got) != want {
			t.Fatal("EOF/newline produced a phantom source line")
		}
	}
}

func TestReadLongAndBinaryLines(t *testing.T) {
	// Use a small subprocess environment; the large line is generated there.
	cmd := helper(t, "large", "")
	got, consumed, err := ReadWithLimit(context.Background(), cmd, []int{1}, 8192)
	if !errors.Is(err, errReadLimit) || len(got) != 0 || consumed != 8192 || cmd.ProcessState == nil {
		t.Fatal("unfinished source at read limit was presented as a line")
	}
	// A temporary Git blob avoids Windows' small subprocess environment limit.
	dir := t.TempDir()
	data := strings.Repeat("x", MaxLineBytes+20) + "\r\nshort\n\x00bad\xffvalue\n"
	if err := exec.Command("git", "init", "--bare", dir).Run(); err != nil {
		t.Fatal(err)
	}
	hash := exec.Command("git", "--git-dir="+dir, "hash-object", "-w", "--stdin")
	hash.Stdin = strings.NewReader(data)
	sha, err := hash.Output()
	if err != nil {
		t.Fatal(err)
	}
	blob := func() *exec.Cmd {
		return exec.Command("git", "--git-dir="+dir, "cat-file", "blob", strings.TrimSpace(string(sha)))
	}
	got, err = Read(context.Background(), blob(), []int{1, 2, 3})
	if err != nil || len(got) != 3 || len(got[1].Text) != MaxLineBytes || !got[1].Truncated ||
		got[2].Text != "short" || got[2].Truncated || got[3].Text != "\x00bad\uFFFDvalue" || !utf8.ValidString(got[3].Text) {
		t.Fatal("long/binary source context incorrect")
	}
	got, err = Read(context.Background(), blob(), []int{2})
	if err != nil || len(got) != 1 || got[2].Text != "short" {
		t.Fatal("long skipped line blocked a later requested line")
	}
}

func TestReadCancellationAndEarlyStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	cmd := helper(t, "wait", "")
	start := time.Now()
	_, err := Read(ctx, cmd, []int{1})
	if !errors.Is(err, context.DeadlineExceeded) || cmd.ProcessState == nil || time.Since(start) > 5*time.Second {
		t.Fatal("cancelled source read was not killed/reaped promptly")
	}
	cmd = helper(t, "data", "first\nsecond\n")
	got, err := Read(context.Background(), cmd, []int{1})
	if err != nil || got[1].Text != "first" || cmd.ProcessState == nil {
		t.Fatal("early stop did not retain the requested line and reap")
	}
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	cmd = helper(t, "wait", "")
	if _, err := Read(ctx, cmd, []int{1}); !errors.Is(err, context.Canceled) || cmd.Process != nil {
		t.Fatal("already cancelled read started its command")
	}
}

func TestReadFixedMaximum(t *testing.T) {
	cmd := helper(t, "large", "")
	got, consumed, err := ReadWithLimit(context.Background(), cmd, []int{2}, MaxReadBytes+4096)
	if !errors.Is(err, errReadLimit) || consumed != MaxReadBytes || len(got) != 0 || cmd.ProcessState == nil {
		t.Fatal("fixed maximum source read was not enforced")
	}
}
