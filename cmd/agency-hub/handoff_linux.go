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
	want := "v1 gateway-production " + instance + "\n"
	if selectedRun != "" {
		want = "v2 gateway-production selected-only " + instance + " " + selectedRun + "\n"
	}
	return lockMarkedWorker(dir, instance, want)
}

func lockMarkedWorker(dir, instance, want string) (*os.File, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || instance == "" || strings.ContainsAny(instance, " \t\r\n/") {
		return nil, errors.New("invalid agency worker handoff configuration")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return nil, errors.New("untrusted agency worker handoff directory")
	}
	lock, err := workerControlFile(dir, "worker.lock")
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, errors.New("agency worker lock unavailable")
	}
	if err := matchWorkerOwner(dir, want); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func workerControlFile(dir, name string) (*os.File, error) {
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

func matchWorkerOwner(dir, want string) error {
	marker, err := workerControlFile(dir, "owner")
	if err != nil {
		return err
	}
	defer marker.Close()
	var buf [257]byte
	n, err := marker.Read(buf[:])
	if err != nil || string(buf[:n]) != want {
		return errors.New("agency worker owner mismatch")
	}
	return nil
}

// The first migration must keep the same validated container for the OPS
// bridge. A v1 owner or a v2 projection must never grant this authority.
func lockStandby(dir, instance, run string) (*os.File, error) {
	if run == "" || strings.ContainsAny(run, " \t\r\n/") {
		return nil, errors.New("invalid standby run")
	}
	return lockMarkedWorker(dir, instance, standbyOwner(instance, run))
}

func standbyOwner(instance, run string) string {
	return "v3 gateway-production full-once " + instance + " " + run + "\n"
}

func sameStandbyGrant(lock *os.File, dir, instance, run string) bool {
	old, err := lock.Stat()
	if err != nil {
		return false
	}
	cur, err := os.Lstat(filepath.Join(dir, "worker.lock"))
	return err == nil && os.SameFile(old, cur) && matchWorkerOwner(dir, standbyOwner(instance, run)) == nil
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
	return armOnce(ctx, dir, config.InstanceID, false, func(ctx context.Context, _ func() bool) (<-chan struct{}, error) {
		return facts.StartDomesticCommissionProjection(ctx)
	})
}

func armFullStandby(ctx context.Context, dir string, config agencyhub.Config, app *agencyhub.App) (func(), error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || config.InstanceID == "" || strings.ContainsAny(config.InstanceID, " \t\r\n/") ||
		config.ReconcileInterval <= 0 || os.Getenv("AGENCY_HUB_RECONCILE_MOUNTS") == "" || os.Getenv("AGENCY_HUB_PREVIOUS_COMMISSION_OWNER") != "" {
		return nil, errors.New("invalid full standby handoff configuration")
	}
	return armOnce(ctx, dir, config.InstanceID, true, app.StartStandbyWorker)
}

// One run ID per process. A standby authorization is issued only after
// independent proof the unfenced predecessor cannot take new work.
func armOnce(ctx context.Context, dir, instance string, full bool, start func(context.Context, func() bool) (<-chan struct{}, error)) (func(), error) {
	role, acquire := "selected-only", lockWorker
	if full {
		role, acquire = "full-once", lockStandby
	}
	run := rand.Text()
	label := fmt.Sprintf("instance=%q run=%s", instance, run)
	prefix := "agency " + role + " "
	commands := make(chan os.Signal, 2)
	signal.Notify(commands, syscall.SIGUSR1, syscall.SIGUSR2)
	ctx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		common.SysLog(prefix + "armed " + label)
		for {
			select {
			case <-ctx.Done():
				return
			case cmd := <-commands:
				if cmd == syscall.SIGUSR1 {
					common.SysLog(prefix + "disarmed " + label)
					return
				}
			}
			lock, err := acquire(dir, instance, run)
			if err != nil {
				common.SysError(prefix + "authorization refused " + label)
				if full {
					return
				}
				continue
			}
			granted := func() bool {
				if !sameStandbyGrant(lock, dir, instance, run) {
					return false
				}
				select {
				case <-commands:
					return false
				default:
					return ctx.Err() == nil
				}
			}
			if ctx.Err() != nil {
				lock.Close()
				return
			}
			done, err := start(ctx, granted)
			if err != nil {
				lock.Close()
				if errors.Is(err, agencyhub.ErrStandbyPreflight) {
					common.SysError(prefix + "preflight refused " + label)
				} else {
					common.SysError(prefix + "readiness refused " + label)
				}
				if full {
					// A failed check consumes this grant. Rebuild the evidence
					// for a new run; queued signals must not retry activation.
					return
				}
				continue
			}
			common.SysLog(prefix + "started " + label)
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
				case cmd := <-commands:
					if cmd == syscall.SIGUSR1 {
						cancel()
					}
				}
			}
			common.SysLog(prefix + "drain requested " + label)
			<-done
			if err := lock.Close(); err != nil {
				common.SysError(prefix + "lock release failed " + label)
				return
			}
			common.SysLog(prefix + "drained " + label)
			return
		}
	}()
	return func() {
		cancel()
		<-finished
		signal.Stop(commands)
	}, nil
}
