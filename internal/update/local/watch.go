package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	installscript "github.com/shaul/mesh/scripts/install"
)

const watchCommand = "update-watch"

type trialTiming struct {
	deadline time.Duration
	restore  time.Duration
	soak     time.Duration
	sample   time.Duration
}

func updateTiming() trialTiming {
	timing := trialTiming{deadline: 4 * time.Minute, restore: 4 * time.Minute, soak: time.Minute, sample: time.Second}
	configureFixtureTiming(&timing)
	return timing
}

// Resume starts the previous image when an active record has lost its watcher.
// Flock, not a PID existence test, identifies the owner even after PID reuse.
func Resume(state, executable string, manual bool) error {
	record, err := readTrial(state)
	if err != nil {
		return err
	}
	if record.Phase == "" {
		if manual {
			return errors.New("no active Mesh update trial to resume")
		}
		return nil
	}
	lock, err := lockExecutable(executable)
	if errors.Is(err, errUpdateBusy) && !manual {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close() //nolint:errcheck // closing our copy leaves the watcher holding the lock
	return resumeLocked(state, executable, lock, manual)
}

func resumeLocked(state, executable string, lock *os.File, manual bool) error {
	record, err := readTrial(state)
	if err != nil || record.Phase == "" {
		return err
	}
	if err := verifyPrevious(executable, record); err != nil {
		return err
	}
	if manual && record.Phase == rollingBack {
		record.Deadline = time.Now().Add(updateTiming().restore)
		if err := writeTrial(state, record); err != nil {
			return err
		}
	}
	process, err := startWatcher(state, executable, lock, nil)
	if err != nil {
		return err
	}
	if err := process.Release(); err != nil {
		return fmt.Errorf("detach Mesh update watcher: %w", err)
	}
	return nil
}

func verifyPrevious(executable string, record trialRecord) error {
	digest, err := fileDigest(executable + ".previous")
	if err != nil {
		return err
	}
	if digest != record.From.Digest {
		return errors.New("Mesh recovery executable does not match the update trial")
	}
	return nil
}

func watcherCommand(state, executable, mode string, lock, parent *os.File) *exec.Cmd {
	cmd := exec.Command(executable+".previous", watchCommand, mode, state, executable) //nolint:gosec // private recovery image verified or just preserved by the lock owner
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{lock}
	if parent != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, parent)
		cmd.Args = append(cmd.Args, "--handoff")
	}
	return cmd
}

func startWatcher(state, executable string, lock, parent *os.File) (*os.Process, error) {
	cmd := watcherCommand(state, executable, "--supervise", lock, parent)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start Mesh update watcher: %w", err)
	}
	return cmd.Process, nil
}

// WatchEntry runs either side of the detached watcher. The supervisor keeps
// recovery runnable even if the watcher dies after the service hits its start limit.
func WatchEntry(args []string) error {
	if len(args) < 3 || len(args) > 4 || !filepath.IsAbs(args[1]) || !filepath.IsAbs(args[2]) {
		return errors.New("invalid Mesh update watcher invocation")
	}
	lock := os.NewFile(3, "installation lock")
	defer lock.Close() //nolint:errcheck // held until watch exit
	info, err := lock.Stat()
	if err != nil {
		return fmt.Errorf("inspect inherited Mesh update lock: %w", err)
	}
	onDisk, err := os.Stat(args[2] + ".lock")
	if err != nil || !os.SameFile(info, onDisk) {
		return errors.New("Mesh update watcher did not inherit the installation lock")
	}
	var parent *os.File
	if len(args) == 4 && args[3] == "--handoff" {
		parent = os.NewFile(4, "updater lifetime")
		defer parent.Close() //nolint:errcheck // read end only
	}
	switch args[0] {
	case "--supervise":
		return superviseWatch(args[1], args[2], lock, parent)
	case "--watch":
		return watchTrial(args[1], args[2], parent)
	default:
		return errors.New("invalid Mesh update watcher mode")
	}
}

func superviseWatch(state, executable string, lock, parent *os.File) error {
	for {
		record, err := readTrial(state)
		if err != nil || record.Phase == "" {
			return err
		}
		if err := verifyPrevious(executable, record); err != nil {
			return err
		}
		cmd := watcherCommand(state, executable, "--watch", lock, parent)
		if err := cmd.Start(); err != nil {
			if record.Phase == armed && record.WatcherPID == 0 {
				return errors.Join(fmt.Errorf("launch Mesh update watcher: %w", err), clearTrial(state))
			}
			log.Printf("Mesh update watcher could not start: %v", err)
			time.Sleep(updateTiming().sample)
			continue
		}
		if err := cmd.Wait(); err != nil {
			log.Printf("Mesh update watcher exited: %v", err)
			time.Sleep(updateTiming().sample)
		}
	}
}

func watchTrial(state, executable string, parent *os.File) error {
	r, err := readTrial(state)
	if err != nil || r.Phase == "" {
		return err
	}
	if r.Phase == armed && parent != nil {
		r, err = awaitHandoff(state, r, parent)
		if err != nil || r.Phase == "" {
			return err
		}
	}
	r.WatcherPID = os.Getpid()
	return settleTrial(state, executable, r)
}

func awaitHandoff(state string, r trialRecord, parent *os.File) (trialRecord, error) {
	// An already acknowledged updater may be writing trial.json while its
	// first watcher is being replaced. Only the first watcher writes armed.
	if r.WatcherPID == 0 {
		r.WatcherPID = os.Getpid()
		if err := writeTrial(state, r); err != nil {
			return r, err
		}
	}
	if _, err := io.Copy(io.Discard, parent); err != nil {
		return r, fmt.Errorf("wait for Mesh updater: %w", err)
	}
	return readTrial(state)
}

func settleTrial(state, executable string, r trialRecord) error {
	installed, err := fileDigest(executable)
	if err != nil {
		return err
	}
	switch {
	case r.Phase == armed && installed == r.From.Digest:
		return errors.Join(clearStage(executable+".update-candidate"), clearTrial(state))
	case r.Phase == rollingBack && (installed == r.From.Digest || installed == r.To.Digest):
		if err := writeTrial(state, r); err != nil {
			return err
		}
		return restoreTrial(state, executable, r, installed)
	case (r.Phase == armed || r.Phase == trial) && installed == r.To.Digest:
		return assessTrial(state, executable, r)
	default:
		return finishTrial(state, r, failed, "unexpected_installed_digest")
	}
}

func assessTrial(state, executable string, r trialRecord) error {
	r.Phase = trial
	if err := syncParent(executable); err != nil {
		return err
	}
	if err := writeTrial(state, r); err != nil {
		return err
	}
	if paused := fixtureWatchPoint(state, "trial-health"); paused > 0 {
		// Trial sampling has not started during the fixture's deliberate stop.
		r.Deadline = r.Deadline.Add(paused)
		if err := writeTrial(state, r); err != nil {
			return err
		}
	}
	reason := checkTrialHealth(state, r, updateTiming())
	if reason == "" {
		return finishTrial(state, r, committed, "")
	}
	if r.To.StateVersion != r.From.StateVersion {
		return finishTrial(state, r, failed, "after_migration")
	}
	r.Phase, r.Reason = rollingBack, reason
	r.Deadline = time.Now().Add(updateTiming().restore)
	if err := writeTrial(state, r); err != nil {
		return err
	}
	return restoreTrial(state, executable, r, r.To.Digest)
}

func finishTrial(state string, r trialRecord, result, reason string) error {
	r.Phase, r.Result, r.Reason, r.WatcherPID = "", result, reason, 0
	return writeTrial(state, r)
}

func restoreTrial(state, executable string, r trialRecord, installed string) error {
	if installed != r.From.Digest {
		fixtureWatchPoint(state, "rolling-back")
		if err := restorePrevious(executable, r); err != nil {
			return errors.Join(err, finishTrial(state, r, failed, "restore_failed"))
		}
	}
	if err := syncParent(executable); err != nil {
		return errors.Join(err, finishTrial(state, r, failed, "restore_failed"))
	}
	fixtureWatchPoint(state, "restored")
	return restartRestored(state, r)
}

func restorePrevious(executable string, r trialRecord) error {
	if err := verifyPrevious(executable, r); err != nil {
		return err
	}
	previous, err := os.Open(executable + ".previous") //nolint:gosec // verified recovery image
	if err != nil {
		return fmt.Errorf("open Mesh recovery image: %w", err)
	}
	defer previous.Close() //nolint:errcheck // read-only
	info, err := previous.Stat()
	if err != nil {
		return fmt.Errorf("inspect Mesh recovery image: %w", err)
	}
	return replaceFile(executable, info.Mode().Perm(), func(out *os.File) error {
		if _, err := io.Copy(out, previous); err != nil {
			return fmt.Errorf("copy Mesh recovery executable: %w", err)
		}
		return nil
	})
}

func restartRestored(state string, r trialRecord) error {
	// A resumed watcher may find the previous restart already completed.
	if readyPID(state, r.From.Digest) != 0 {
		return finishTrial(state, r, rolledBack, r.Reason)
	}
	if !time.Now().Before(r.Deadline) {
		return finishTrial(state, r, failed, "restored_not_ready")
	}
	if err := restartService(r.Deadline); err != nil {
		reason := "restore_restart_failed"
		if !time.Now().Before(r.Deadline) {
			reason = "restored_not_ready"
		}
		return errors.Join(err, finishTrial(state, r, failed, reason))
	}
	timing := updateTiming()
	for time.Now().Before(r.Deadline) {
		if readyPID(state, r.From.Digest) != 0 {
			return finishTrial(state, r, rolledBack, r.Reason)
		}
		time.Sleep(timing.sample)
	}
	return finishTrial(state, r, failed, "restored_not_ready")
}

func restartService(deadline time.Time) error {
	unit := installscript.SystemdUnit
	target := installscript.LaunchdLabel
	configureFixtureService(&unit, &target)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if runtime.GOOS == linuxPlatform {
		if err := managerCommand(ctx, "systemctl", "--user", "reset-failed", unit); err != nil {
			log.Printf("Mesh update reset start limit: %v", err)
		}
		return managerCommand(ctx, "systemctl", "--user", "--no-block", "restart", unit)
	}
	uid := strconv.Itoa(os.Getuid())
	for _, domain := range []string{"gui/" + uid, "user/" + uid} {
		if managerCommand(ctx, "launchctl", "print", domain+"/"+target) == nil {
			return managerCommand(ctx, "launchctl", "kickstart", "-k", domain+"/"+target)
		}
	}
	return errors.New("Mesh launchd service is not loaded")
}

func managerCommand(ctx context.Context, executable string, args ...string) error {
	out, err := exec.CommandContext(ctx, executable, args...).CombinedOutput() //nolint:gosec // only the local native service managers and their own unit names are used
	if err != nil {
		return fmt.Errorf("restart managed Mesh: %s: %w: %s", executable, err, out)
	}
	return nil
}
