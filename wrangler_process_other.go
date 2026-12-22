//go:build !unix

package main

import (
	"context"
	"os/exec"
)

// Platforms without Unix process groups use Go's direct process cancellation.
func wranglerCommand(ctx context.Context, path string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, path, args...)
}
