//go:build unix

package main

import (
	"context"
	"io"
	"os"
	"testing"
	"time"
)

func TestRejectWorldWritableWrangler(t *testing.T) {
	t.Chdir(t.TempDir())
	file, err := os.CreateTemp(t.TempDir(), "wrangler")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file.Name(), 0o702); err != nil {
		t.Fatal(err)
	}
	if _, err := wranglerExecutable(file.Name()); err == nil {
		t.Fatal("accepted world-writable Wrangler executable")
	}
}

func TestCancelWranglerStopsChild(t *testing.T) {
	// The launcher waits for a child that holds the write end of the pipe.
	// EOF confirms both processes exited, even if the child has yet to be reaped.
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	if err := reader.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := wranglerCommand(ctx, "/bin/sh", "-c", `sh -c 'printf x; exec sleep 15' & wait`)
	cmd.Stdout = writer
	if err := cmd.Start(); err != nil {
		_ = writer.Close()
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var ready [1]byte
	_, readErr := io.ReadFull(reader, ready[:])
	cancel()
	waitErr := cmd.Wait()
	if readErr != nil {
		t.Fatalf("waiting for child: %v", readErr)
	}
	if waitErr == nil {
		t.Fatal("launcher exited successfully after cancellation")
	}
	if _, err := reader.Read(ready[:]); err != io.EOF {
		t.Fatalf("expected child to close pipe on cancellation, got %v", err)
	}
}
