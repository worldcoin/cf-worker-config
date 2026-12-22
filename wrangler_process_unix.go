//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func wranglerCommand(ctx context.Context, path string, args ...string) *exec.Cmd {
	// The trusted workflow pins Wrangler. wranglerExecutable checks the resolved path.
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- Validated absolute path and separate argv, without a shell.
	// The Wrangler launcher spawns Node to perform the actual secret writes.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return cmd
}
