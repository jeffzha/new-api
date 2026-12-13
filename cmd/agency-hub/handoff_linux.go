package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/agencyhub"
	"golang.org/x/sys/unix"
)

// One read-only regional bind mount, on one host. The owner marker may be
// replaced atomically by the operator. The lock inode must NEVER be replaced.
func lockWorker(dir, instance, selectedRun string) (*os.File, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || instance == "" || strings.ContainsAny(instance, " \t\r\n/") {
		return nil, errors.New("invalid agency worker handoff configuration")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return nil, errors.New("untrusted agency worker handoff directory")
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
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, errors.New("agency worker lock unavailable")
	}
	marker, err := open("owner")
	if err != nil {
		lock.Close()
		return nil, err
	}
	defer marker.Close()
	var buf [257]byte
	n, err := marker.Read(buf[:])
	want := "v1 gateway-production " + instance + "\n"
	if selectedRun != "" {
		// Separate authorizations, same lock. A marker for this narrow
		// role must never authorize the entire legacy job set.
		want = "v2 gateway-production selected-only " + instance + " " + selectedRun + "\n"
	}
	if err != nil || string(buf[:n]) != want {
		lock.Close()
		return nil, errors.New("agency worker owner mismatch")
	}
	return lock, nil
}

func acquireWorker(dir, instance string) (*os.File, chan os.Signal, error) {
	lock, err := lockWorker(dir, instance, "")
	if err != nil {
		return nil, nil, err
	}
	drain := make(chan os.Signal, 1)
	signal.Notify(drain, syscall.SIGUSR1)
	return lock, drain, nil
}

// A state slot can take the selected queue without taking over any ordinary
// duties of a pre-handoff Hub. One activation per process: a drained slot or
// a restart with the same name cannot consume a stale operator request.
func armSelectedProjection(ctx context.Context, dir string, config agencyhub.Config) (func(), error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || config.InstanceID == "" || strings.ContainsAny(config.InstanceID, " \t\r\n/") {
		return nil, errors.New("invalid selected handoff configuration")
	}
	// Keep the serving app's old-order capabilities. Only the private copy
	// used by this projection is fact-only. Never call StartBackground here.
	config.CommissionEnabled, config.WithdrawalsEnabled = false, false
	facts := agencyhub.New(model.DB, model.LOG_DB, config)
	run := rand.Text()
	label := fmt.Sprintf("instance=%q run=%s", config.InstanceID, run)
	commands := make(chan os.Signal, 2)
	signal.Notify(commands, syscall.SIGUSR1, syscall.SIGUSR2)
	ctx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		common.SysLog("agency selected-only armed " + label)
		for {
			select {
			case <-ctx.Done():
				return
			case cmd := <-commands:
				if cmd == syscall.SIGUSR1 {
					common.SysLog("agency selected-only disarmed " + label)
					return
				}
			}
			lock, err := lockWorker(dir, config.InstanceID, run)
			if err != nil {
				common.SysError("agency selected-only authorization refused " + label)
				continue
			}
			done, err := facts.StartDomesticCommissionProjection(ctx)
			if err != nil {
				lock.Close()
				common.SysError("agency selected-only readiness refused " + label)
				continue
			}
			common.SysLog("agency selected-only started " + label)
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
				case cmd := <-commands:
					if cmd == syscall.SIGUSR1 {
						cancel()
					}
				}
			}
			common.SysLog("agency selected-only drain requested " + label)
			<-done
			if err := lock.Close(); err != nil {
				common.SysError("agency selected-only lock release failed " + label)
				return
			}
			common.SysLog("agency selected-only drained " + label)
			return
		}
	}()
	return func() {
		cancel()
		<-finished
		signal.Stop(commands)
	}, nil
}
