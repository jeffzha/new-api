package main

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWorkerHandoffExclusiveUntilExit(t *testing.T) {
	if dir := os.Getenv("LOCAL_HUB_LOCK_FIXTURE"); dir != "" {
		lock, signals, err := acquireWorker(dir, "green")
		if os.Getenv("LOCAL_HUB_EXPECT_BUSY") == "1" {
			require.ErrorContains(t, err, "lock unavailable")
			return
		}
		require.NoError(t, err)
		signal.Stop(signals)
		require.NoError(t, lock.Close())
		return
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "owner")
	lockPath := filepath.Join(dir, "worker.lock")
	require.NoError(t, os.WriteFile(lockPath, nil, 0600))
	require.NoError(t, os.WriteFile(marker, []byte("v1 gateway-production blue\n"), 0600))
	_, _, err := acquireWorker(dir, "green")
	require.ErrorContains(t, err, "owner mismatch")
	held, signals, err := acquireWorker(dir, "blue")
	require.NoError(t, err)
	defer held.Close()
	defer signal.Stop(signals)
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGUSR1))
	select {
	case <-signals:
	case <-time.After(2 * time.Second):
		t.Fatal("drain signal not received")
	}
	require.NoError(t, os.WriteFile(marker+".new", []byte("v1 gateway-production green\n"), 0600))
	require.NoError(t, os.Rename(marker+".new", marker))
	probe := func(busy string) {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWorkerHandoffExclusiveUntilExit$")
		cmd.Env = append(os.Environ(), "LOCAL_HUB_LOCK_FIXTURE="+dir, "LOCAL_HUB_EXPECT_BUSY="+busy)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	probe("1")
	require.NoError(t, held.Close())
	probe("0")
	_, _, err = acquireWorker(dir, "blue")
	require.ErrorContains(t, err, "owner mismatch")
	_, err = lockWorker(dir, "green", "selected-run")
	require.ErrorContains(t, err, "owner mismatch", "a full worker marker must not switch on a state slot")
	require.NoError(t, os.WriteFile(marker+".new", []byte("v2 gateway-production selected-only green selected-run\n"), 0600))
	require.NoError(t, os.Rename(marker+".new", marker))
	_, _, err = acquireWorker(dir, "green")
	require.ErrorContains(t, err, "owner mismatch", "a selected marker must never activate the full worker")
	_, err = lockWorker(dir, "green", "new-run")
	require.ErrorContains(t, err, "owner mismatch", "a restarted process cannot reuse stale approval")
	owner, err := lockWorker(dir, "green", "selected-run")
	require.NoError(t, err)
	probe("1")
	_, err = lockWorker(dir, "green", "selected-run")
	require.ErrorContains(t, err, "lock unavailable")
	require.NoError(t, owner.Close())
	require.NoError(t, os.Remove(lockPath))
	require.NoError(t, os.Symlink(marker, lockPath))
	_, _, err = acquireWorker(dir, "green")
	require.Error(t, err)
}
