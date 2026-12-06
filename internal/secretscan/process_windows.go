package secretscan

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

func configureScannerProcess(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		// Kill the Git grandchildren as well as Betterleaks. Taskkill is a system
		// binary, invoked directly; no command interpreter or source is run.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		kill := exec.CommandContext(ctx, filepath.Join(os.Getenv("SystemRoot"), "System32", "taskkill.exe"),
			"/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
		kill.Stdout, kill.Stderr = io.Discard, io.Discard
		_ = kill.Run()
		return cmd.Process.Kill()
	}
}
