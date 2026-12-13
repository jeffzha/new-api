package main

import (
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// One read-only regional bind mount, on one host. The owner marker may be
// replaced atomically by the operator. The lock inode must NEVER be replaced.
func acquireWorker(dir, instance string) (*os.File, chan os.Signal, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || instance == "" || strings.ContainsAny(instance, " \t\r\n/") {
		return nil, nil, errors.New("invalid agency worker handoff configuration")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return nil, nil, errors.New("untrusted agency worker handoff directory")
	}
	open := func(name string) (*os.File, error) {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 || st.Size() > 256 {
			f.Close()
			return nil, errors.New("invalid agency worker control file")
		}
		return f, nil
	}
	lock, err := open("worker.lock")
	if err != nil {
		return nil, nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, nil, errors.New("agency worker lock unavailable")
	}
	marker, err := open("owner")
	if err != nil {
		lock.Close()
		return nil, nil, err
	}
	defer marker.Close()
	var buf [257]byte
	n, err := marker.Read(buf[:])
	if err != nil || string(buf[:n]) != "v1 gateway-production "+instance+"\n" {
		lock.Close()
		return nil, nil, errors.New("agency worker owner mismatch")
	}
	drain := make(chan os.Signal, 1)
	signal.Notify(drain, syscall.SIGUSR1)
	return lock, drain, nil
}
