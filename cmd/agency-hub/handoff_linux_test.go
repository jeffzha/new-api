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
	"golang.org/x/sys/unix"
)

func TestDomesticWorkerDrainWithoutHandoffGrant(t *testing.T) {
	require.Nil(t, domesticDrain("gateway-overseas", "blue", "blue"))
	require.Nil(t, domesticDrain("gateway-production", "", ""))
	require.Nil(t, domesticDrain("gateway-production", "blue", "green"))
	request := domesticDrain("gateway-production", "blue", "blue")
	require.NotNil(t, request)
	defer signal.Stop(request)
	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGUSR1))
	select {
	case sig := <-request:
		require.Equal(t, syscall.SIGUSR1, sig)
	case <-time.After(2 * time.Second):
		t.Fatal("domestic drain request not received")
	}
}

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
	selected := "v2 gateway-production selected-only green selected-run\n"
	require.True(t, sameWorkerGrant(owner, dir, selected))
	require.NoError(t, os.WriteFile(marker+".new", []byte("v2 gateway-production selected-only green next-run\n"), 0600))
	require.NoError(t, os.Rename(marker+".new", marker))
	require.False(t, sameWorkerGrant(owner, dir, selected))
	probe("1")
	_, err = lockWorker(dir, "green", "selected-run")
	require.ErrorContains(t, err, "lock unavailable")
	require.NoError(t, owner.Close())
	require.NoError(t, os.Remove(lockPath))
	require.NoError(t, os.Symlink(marker, lockPath))
	_, _, err = acquireWorker(dir, "green")
	require.Error(t, err)
}

func TestStandbyRejectsStaleRunAndRevokedGrant(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "owner")
	path := filepath.Join(dir, "worker.lock")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	mark := func(text string) {
		t.Helper()
		require.NoError(t, os.WriteFile(marker+".new", []byte(text+"\n"), 0600))
		require.NoError(t, os.Rename(marker+".new", marker))
	}
	for _, wrong := range []string{"v1 gateway-production blue", "v2 gateway-production selected-only blue run1", "v3 overseas full-once blue run1", "v3 gateway-production full-once green run1", "v3 gateway-production full-once blue old-run", "v4 gateway-production ordinary-only blue run1"} {
		mark(wrong)
		_, err := lockMarkedWorker(dir, "blue", standbyOwner("blue", "run1"))
		require.ErrorContains(t, err, "owner mismatch")
	}
	mark("v4 gateway-production ordinary-only blue run1")
	for _, wrong := range []string{workerOwner("blue", ""), workerOwner("blue", "run1"), ordinaryOwner("blue", "run2")} {
		_, err := lockMarkedWorker(dir, "blue", wrong)
		require.ErrorContains(t, err, "owner mismatch")
	}
	ordinary, err := lockMarkedWorker(dir, "blue", ordinaryOwner("blue", "run1"))
	require.NoError(t, err)
	mark("v3 gateway-production full-once green run2")
	require.False(t, sameWorkerGrant(ordinary, dir, ordinaryOwner("blue", "run1")))
	_, err = lockMarkedWorker(dir, "green", standbyOwner("green", "run2"))
	require.ErrorContains(t, err, "lock unavailable")
	require.NoError(t, ordinary.Close())
	const grant = "v3 gateway-production full-once blue run1"
	mark(grant)
	_, err = lockMarkedWorker(dir, "blue", ordinaryOwner("blue", "run1"))
	require.ErrorContains(t, err, "owner mismatch")
	_, err = lockWorker(dir, "blue", "")
	require.ErrorContains(t, err, "owner mismatch")
	_, err = lockWorker(dir, "blue", "run1")
	require.ErrorContains(t, err, "owner mismatch")
	lock, err := lockMarkedWorker(dir, "blue", standbyOwner("blue", "run1"))
	require.NoError(t, err)
	defer lock.Close()
	require.True(t, sameWorkerGrant(lock, dir, grant+"\n"))
	mark("v3 gateway-production full-once green run2")
	require.False(t, sameWorkerGrant(lock, dir, grant+"\n"))
	_, err = lockMarkedWorker(dir, "green", standbyOwner("green", "run2"))
	require.ErrorContains(t, err, "lock unavailable")
	mark(grant)
	require.NoError(t, os.Rename(path, path+".prior"))
	require.NoError(t, os.WriteFile(path, nil, 0600))
	require.False(t, sameWorkerGrant(lock, dir, grant+"\n"))
	mark("v2 gateway-production selected-only green run2")
	_, err = lockWorker(dir, "green", "run2")
	require.ErrorContains(t, err, "lock unavailable", "a re-created file must not split ownership")
}

func TestWorkerHandoffCoexistsWithFileOnlyPredecessor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "worker.lock")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "owner"), []byte("v2 gateway-production selected-only green run2\n"), 0600))
	old, err := os.Open(path)
	require.NoError(t, err)
	defer old.Close()
	require.NoError(t, unix.Flock(int(old.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	pinned, err := openWorkerLock(dir, "green")
	require.NoError(t, err)
	defer pinned.Close()
	_, err = lockWorker(dir, "green", "run2")
	require.ErrorContains(t, err, "lock unavailable")
	require.NoError(t, unix.Flock(int(old.Fd()), unix.LOCK_UN))
	green, err := lockWorker(dir, "green", "run2")
	require.NoError(t, err)
	require.True(t, pinned.matches(green))
	require.ErrorIs(t, unix.Flock(int(old.Fd()), unix.LOCK_EX|unix.LOCK_NB), unix.EWOULDBLOCK)
	require.NoError(t, green.Close())
	require.NoError(t, unix.Flock(int(old.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	require.NoError(t, os.Rename(path, path+".old"))
	require.NoError(t, os.WriteFile(path, nil, 0600))
	replacement, err := lockWorker(dir, "green", "run2")
	require.NoError(t, err)
	defer replacement.Close()
	require.False(t, pinned.matches(replacement), "the previous build still holds the originally reviewed file")
}
