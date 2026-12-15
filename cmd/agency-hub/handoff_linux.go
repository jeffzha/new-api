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

// Keep the original file lock for older builds. Also lock the regional bind
// directory so recreating worker.lock cannot admit a second upgraded worker.
type workerLock struct {
	directory, file *os.File
}

func (l *workerLock) Close() error {
	return errors.Join(l.file.Close(), l.directory.Close())
}

func lockWorker(dir, instance, selectedRun string) (*workerLock, error) {
	return lockMarkedWorker(dir, instance, workerOwner(instance, selectedRun))
}

func workerOwner(instance, selectedRun string) string {
	if selectedRun != "" {
		return "v2 gateway-production selected-only " + instance + " " + selectedRun + "\n"
	}
	return "v1 gateway-production " + instance + "\n"
}

func openWorkerLock(dir, instance string) (*workerLock, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || instance == "" || strings.ContainsAny(instance, " \t\r\n/") {
		return nil, errors.New("invalid agency worker handoff configuration")
	}
	directory, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := directory.Stat()
	if err != nil || info.Mode().Perm()&0022 != 0 {
		directory.Close()
		return nil, errors.New("untrusted agency worker handoff directory")
	}
	file, err := workerControlFile(dir, "worker.lock")
	if err != nil {
		directory.Close()
		return nil, err
	}
	return &workerLock{directory: directory, file: file}, nil
}

func (l *workerLock) current() bool {
	for _, f := range []*os.File{l.directory, l.file} {
		pinned, err := f.Stat()
		if err != nil {
			return false
		}
		current, err := os.Lstat(f.Name())
		if err != nil || !os.SameFile(pinned, current) || current.Mode().Perm()&0022 != 0 {
			return false
		}
	}
	return true
}

// Keep the original descriptors open until the grant check. Inode numbers
// cannot be recycled while a candidate still holds the unlinked files.
func (l *workerLock) matches(other *workerLock) bool {
	for _, pair := range [][2]*os.File{{l.directory, other.directory}, {l.file, other.file}} {
		old, err := pair[0].Stat()
		if err != nil {
			return false
		}
		cur, err := pair[1].Stat()
		if err != nil || !os.SameFile(old, cur) {
			return false
		}
	}
	return true
}

func lockMarkedWorker(dir, instance, want string) (*workerLock, error) {
	lock, err := openWorkerLock(dir, instance)
	if err != nil {
		return nil, err
	}
	for _, f := range []*os.File{lock.directory, lock.file} {
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			lock.Close()
			return nil, errors.New("agency worker lock unavailable")
		}
	}
	if !sameWorkerGrant(lock, dir, want) {
		lock.Close()
		return nil, errors.New("agency worker owner mismatch")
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
func standbyOwner(instance, run string) string {
	return "v3 gateway-production full-once " + instance + " " + run + "\n"
}

func ordinaryOwner(instance, run string) string {
	return "v4 gateway-production ordinary-only " + instance + " " + run + "\n"
}

func sameWorkerGrant(lock *workerLock, dir, want string) bool {
	return matchWorkerOwner(dir, want) == nil && lock.current()
}

func domesticDrain(gateway, configured, instance string) chan os.Signal {
	if gateway != "gateway-production" || configured == "" || configured != instance {
		return nil
	}
	return workerDrainSignals()
}

func workerDrainSignals() chan os.Signal {
	drain := make(chan os.Signal, 1)
	signal.Notify(drain, syscall.SIGUSR1)
	return drain
}

func acquireWorker(dir, instance string) (*workerLock, chan os.Signal, error) {
	lock, err := lockWorker(dir, instance, "")
	if err != nil {
		return nil, nil, err
	}
	return lock, workerDrainSignals(), nil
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
	return armOnce(ctx, dir, config.InstanceID, "selected-only", facts.StartDomesticCommissionProjection)
}

func armFullStandby(ctx context.Context, dir string, config agencyhub.Config, app *agencyhub.App) (func(), error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || config.InstanceID == "" || strings.ContainsAny(config.InstanceID, " \t\r\n/") ||
		config.ReconcileInterval <= 0 || os.Getenv("AGENCY_HUB_RECONCILE_MOUNTS") == "" || os.Getenv("AGENCY_HUB_PREVIOUS_COMMISSION_OWNER") != "" {
		return nil, errors.New("invalid full standby handoff configuration")
	}
	if config.KeepSelectedConsumer {
		return armOnce(ctx, dir, config.InstanceID, "ordinary-only", app.StartStandbyWorker)
	}
	return armOnce(ctx, dir, config.InstanceID, "full-once", app.StartStandbyWorker)
}

// One run ID per process. A standby authorization is issued only after
// independent proof the unfenced predecessor cannot take new work.
func armOnce(ctx context.Context, dir, instance, role string, start func(context.Context, func() bool) (<-chan struct{}, error)) (func(), error) {
	var owner func(string, string) string
	switch role {
	case "selected-only":
		owner = workerOwner
	case "full-once":
		owner = standbyOwner
	case "ordinary-only":
		owner = ordinaryOwner
	default:
		return nil, errors.New("invalid agency worker role")
	}
	// Pin both objects before advertising this run. Even when the active
	// predecessor only knows the file lock, never follow a replacement.
	pinned, err := openWorkerLock(dir, instance)
	if err != nil {
		// Preserve the serving slot, without accepting any activation.
		common.SysError("agency " + role + " not armed: handoff lock unavailable")
		return func() {}, nil
	}
	run := rand.Text()
	want := owner(instance, run)
	label := fmt.Sprintf("instance=%q run=%s", instance, run)
	prefix := "agency " + role + " "
	commands := make(chan os.Signal, 2)
	signal.Notify(commands, syscall.SIGUSR1, syscall.SIGUSR2)
	ctx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer pinned.Close()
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
			lock, err := lockMarkedWorker(dir, instance, want)
			if err != nil {
				common.SysError(prefix + "authorization refused " + label)
				if role != "selected-only" {
					return
				}
				continue
			}
			if !pinned.matches(lock) {
				lock.Close()
				common.SysError(prefix + "authorization refused " + label + " lock identity changed")
				common.SysLog(prefix + "disarmed " + label)
				return
			}
			granted := func() bool {
				if !sameWorkerGrant(lock, dir, want) {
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
				// Once the lock was acquired, a failed check consumes the grant.
				// A queued signal must not restart a revoked projection.
				return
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
