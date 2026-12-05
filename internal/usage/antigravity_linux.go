//go:build linux

package usage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shaul/mesh/internal/oneshot"
	"github.com/shaul/mesh/internal/protocol"
	"golang.org/x/sys/unix"
)

const (
	antigravityOutputLimit      = 64 << 10
	antigravityAuthTail         = 512
	antigravityBrowserMark      = "mesh-antigravity-browser-blocked"
	antigravityProcessStatLimit = 4 << 10
)

var antigravityAuthPattern = regexp.MustCompile(
	`(?i)` + antigravityBrowserMark +
		`|not[[:space:]]+(?:signed|logged)[[:space:]]+in` +
		`|signing[[:space:]]+in|please[[:space:]]+(?:sign|log)[[:space:]]+in` +
		`|select[[:space:]]+login[[:space:]]+method|(?:auth(?:entication)?|login)[ _-]+required|unauthenticated` +
		`|keyring[[:space:]]*auth[[:space:]]*:[[:space:]]*timed[[:space:]]+out` +
		`|(?:open|opening|launch|launching)[[:space:]]+(?:(?:your|a|the)[[:space:]]+)?(?:(?:default|web)[[:space:]]+){0,2}browser` +
		`|invalid[_ ]grant|(?:access|oauth)[ _-]+token[[:space:]]+expired` +
		`|refresh(?:ed|ing)?[ _-]+(?:(?:oauth|access|auth)[ _-]+){0,2}(?:token|credential)s?` +
		`|(?:token|credential|oauth)[ _-]+refresh(?:ed|ing)?`,
)

type antigravityAuthObserver struct {
	mu   sync.Mutex
	tail [2]string
	seen bool
}

func (o *antigravityAuthObserver) observe(stream string, chunk []byte) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.seen {
		return true
	}
	i := 0
	if stream == "stderr" {
		i = 1
	}
	text := o.tail[i] + string(chunk)
	o.seen = antigravityAuthPattern.MatchString(text)
	o.tail[i] = strings.Clone(text[max(0, len(text)-antigravityAuthTail):])
	return o.seen
}

func (o *antigravityAuthObserver) detected() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.seen
}

func readAntigravity(ctx context.Context, executable string, record func(launchIdentity) error) ([]protocol.UsageAccount, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read Antigravity quota: %w", err)
	}
	executable, err := antigravityExecutable(executable)
	if err != nil || record == nil {
		return nil, errProviderState
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return nil, errProviderState
	}
	dir, err := os.MkdirTemp("", "mesh-antigravity-")
	if err != nil {
		return nil, errProviderState
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := antigravityBrowserGuards(dir); err != nil {
		return nil, err
	}
	var auth antigravityAuthObserver
	spec := oneshot.Spec{
		Path: executable, Args: []string{executable, "usage", "--json"}, Dir: dir,
		Env:         []string{"HOME=" + home, "PATH=" + dir, "BROWSER=" + filepath.Join(dir, "open"), "TMPDIR=" + dir, "LC_ALL=C", "NO_COLOR=1"},
		OutputBytes: antigravityOutputLimit, Timeout: providerTimeout, ParentDeath: true, Observe: auth.observe,
	}
	return runAntigravityUsage(ctx, spec, &auth, record)
}

func runAntigravityUsage(ctx context.Context, spec oneshot.Spec, auth *antigravityAuthObserver, record func(launchIdentity) error) ([]protocol.UsageAccount, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("start Antigravity quota read: %w", err)
	}
	run, err := oneshot.Start(spec)
	if err != nil {
		return nil, errProviderRequest
	}
	stop := context.AfterFunc(ctx, run.StopNow)
	defer stop()
	// A fast exit can remove /proc before the writer records the launch.
	// The durable launch time still establishes the floor. Zero ticks do not prove exit after a crash.
	process, _ := antigravityProcess(run.PID())
	if err := record(launchIdentity{PID: run.PID(), StartTicks: process.ticks, StartedAt: run.StartedAt().UTC()}); err != nil {
		run.StopNow()
		<-run.Done()
		if auth.detected() {
			return nil, errors.Join(errProbeUnsettled, ErrNeedsLogin)
		}
		return nil, errProbeUnsettled
	}
	<-run.Done()
	if auth.detected() {
		return nil, ErrNeedsLogin
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read Antigravity quota: %w", err)
	}
	result := run.Result()
	if result.TimedOut || result.WaitErr != nil || result.State == nil || !result.State.Success() {
		return nil, errProviderRequest
	}
	if result.Stdout.Truncated || result.Stderr.Truncated {
		return nil, errProviderPayload
	}
	return antigravityQuota(result.Stdout.Bytes, time.Now())
}

func antigravityExecutable(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errProviderState
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", errProviderState
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 ||
		info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return "", errProviderState
	}
	// Privilege-changing exec can clear the parent-death signal.
	if _, err := unix.Getxattr(resolved, "security.capability", nil); !errors.Is(err, unix.ENODATA) {
		return "", errProviderState
	}
	return resolved, nil
}

func antigravityBrowserGuards(dir string) error {
	const blocker = "#!/bin/sh\nprintf '%s\\n' '" + antigravityBrowserMark + "' >&2\nexit 1\n"
	for _, name := range []string{"open", "xdg-open", "gio"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(blocker), 0o700); err != nil { //nolint:gosec // Only the collector owner can execute the private, fixed opener guard.
			return errProviderState
		}
	}
	return nil
}

func antigravityProcessGone(pid int, startTicks uint64) (bool, error) {
	if pid <= 0 || startTicks == 0 {
		return false, errProviderState
	}
	var proc unix.Statfs_t
	if err := unix.Statfs("/proc", &proc); err != nil || proc.Type != unix.PROC_SUPER_MAGIC {
		return false, errProviderState
	}
	process, err := antigravityProcess(pid)
	switch {
	case errors.Is(err, os.ErrNotExist), errors.Is(err, unix.ESRCH):
		return true, nil
	case err != nil:
		return false, errProviderState
	default:
		return process.ticks != startTicks || process.exited, nil
	}
}

type antigravityProcessState struct {
	ticks  uint64
	exited bool
}

func antigravityProcess(pid int) (antigravityProcessState, error) {
	file, err := os.Open("/proc/" + strconv.Itoa(pid) + "/stat") // #nosec G304 -- PID is a numeric local process identity.
	if err != nil {
		return antigravityProcessState{}, fmt.Errorf("open probe identity: %w", err)
	}
	defer func() { _ = file.Close() }()
	stat, err := io.ReadAll(io.LimitReader(file, antigravityProcessStatLimit+1))
	if err != nil {
		return antigravityProcessState{}, fmt.Errorf("read probe identity: %w", err)
	}
	if len(stat) > antigravityProcessStatLimit {
		return antigravityProcessState{}, errProviderState
	}
	return parseAntigravityProcess(string(stat))
}

func parseAntigravityProcess(stat string) (antigravityProcessState, error) {
	end := strings.LastIndex(stat, ") ")
	if end < 0 {
		return antigravityProcessState{}, errProviderState
	}
	fields := strings.Fields(stat[end+2:])
	if len(fields) < 20 || len(fields[0]) != 1 {
		return antigravityProcessState{}, errProviderState
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil || ticks == 0 {
		return antigravityProcessState{}, errProviderState
	}
	return antigravityProcessState{ticks: ticks, exited: fields[0] == "Z" || fields[0] == "X" || fields[0] == "x"}, nil
}
