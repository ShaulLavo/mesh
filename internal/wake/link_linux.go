package wake

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// dropInVersion is the first systemd release that reads drop-ins for .link
// files.
const dropInVersion = 248

const (
	dropInFile = "90-mesh-wake.conf"
	// oldLinkFile is what earlier versions wrote. It replaced the .link file of
	// the card and may be the only place that decides the card's name now. Mesh
	// never changes or removes it.
	oldLinkFile = "90-mesh-wake.link"
)

const wakeOnContents = `# Managed by Mesh. Written by "mesh wake allow", removed by "mesh wake deny".
# Keeps wake on magic packet on across restarts.

[Link]
WakeOnLan=magic
`

const wakeOffContents = `# Managed by Mesh. Written by "mesh wake deny", replaced by "mesh wake allow".
# Keeps wake off across restarts, although the file beside it turns it on.

[Link]
WakeOnLan=off
`

// dropInKind tells whose a file under Mesh's drop-in name is. Only a regular
// file with exactly what Mesh writes is Mesh's.
type dropInKind int

const (
	dropInAbsent dropInKind = iota
	dropInOn
	dropInOff
	dropInForeign
)

// linkFiles keeps the wake setting across restarts through systemd's .link
// files. Mesh adds its one setting in a drop-in, so the settings of others, and
// with them the card's name, stay where they are.
type linkFiles struct {
	// dirs are systemd's directories for .link files, the first one to win
	// first. Mesh writes only there, in dirs[0].
	dirs    []string
	version func(context.Context) (int, error)
	// recorded is the .link file that applied when the card last appeared.
	recorded func(ctx context.Context, device string) (string, error)
	reload   func(context.Context) error
	// cards lists the wired cards that can wake on a magic packet.
	cards   func() ([]string, error)
	turnOff func(device string) error
}

func systemLinkFiles() *linkFiles {
	return &linkFiles{
		dirs: []string{
			"/etc/systemd/network", "/run/systemd/network", "/usr/local/lib/systemd/network",
			"/usr/lib/systemd/network", "/lib/systemd/network",
		},
		version: systemdVersion, recorded: recordedLinkFile, reload: reloadUdevRules,
		cards: wakeableCards, turnOff: clearWOL,
	}
}

func (l *linkFiles) oldPath() string { return filepath.Join(l.dirs[0], oldLinkFile) }

func (l *linkFiles) dropInPath(file string) string {
	return filepath.Join(l.dirs[0], filepath.Base(file)+".d", dropInFile)
}

// lasts reports whether the card still wakes after a restart.
func (l *linkFiles) lasts(ctx context.Context, device string) (bool, error) {
	file, err := l.recorded(ctx, device)
	if err != nil || !present(file) {
		return false, err
	}
	setting, err := l.afterRestart(ctx, file)
	return setting.on, err
}

// allow makes waking last across restarts where systemd can do that, and
// returns what the user has to know. Every run ends in the same state.
func (l *linkFiles) allow(ctx context.Context, device string) ([]string, error) {
	file, err := l.recorded(ctx, device)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(file, ".link") {
		return []string{fmt.Sprintf("Mesh can't keep waking on across restarts, because no systemd .link file applies to %s.", device)}, nil
	}
	if !present(file) {
		return []string{fmt.Sprintf("Restart this machine and run mesh wake allow again to keep waking on: %s applied to %s and is gone.", file, device)}, nil
	}
	notes, err := l.turnOn(ctx, file)
	if err != nil {
		return nil, err
	}
	if file == l.oldPath() {
		notes = append(notes,
			fmt.Sprintf("Mesh left %s from an earlier version in place, because %s could get another name without it.", file, device),
			fmt.Sprintf("To remove it, make sure that you can reach this machine another way and that no network setting depends on the name %s. Then delete the file, restart and run mesh wake allow again.", device))
	}
	kind, err := inspectDropIn(l.dropInPath(file))
	if err != nil || kind != dropInOn {
		return notes, err
	}
	others, err := l.cardsOf(ctx, []string{filepath.Base(file)}, device)
	if err != nil || len(others) == 0 {
		return notes, err
	}
	return append(notes, fmt.Sprintf("From the next restart, waking is also on for %s, because %s applies to it as well.", strings.Join(others, ", "), file)), nil
}

// turnOn adds Mesh's drop-in to file unless waking is on after a restart
// anyway.
func (l *linkFiles) turnOn(ctx context.Context, file string) ([]string, error) {
	setting, err := l.afterRestart(ctx, file)
	if err != nil {
		return nil, err
	}
	path := l.dropInPath(file)
	kind, err := inspectDropIn(path)
	if err != nil {
		return nil, err
	}
	if setting.on && kind == dropInForeign {
		return []string{leftForeign(path)}, nil
	}
	if setting.on {
		return nil, nil
	}
	version, err := l.version(ctx)
	if err != nil {
		return nil, err
	}
	if version < dropInVersion {
		return []string{fmt.Sprintf("Keeping waking on across restarts needs systemd %d or newer; this machine has %d.", dropInVersion, version)}, nil
	}
	if kind == dropInForeign {
		return nil, fmt.Errorf("waking would be off after a restart. %s Add WakeOnLan=magic to it, or remove it and run mesh wake allow again", leftForeign(path))
	}
	if kind != dropInOn {
		if err := l.publish(path, wakeOnContents); err != nil {
			return nil, err
		}
		if err := l.reload(ctx); err != nil {
			return nil, err
		}
	}
	setting, err = l.afterRestart(ctx, file)
	if err != nil || setting.on {
		return nil, err
	}
	return []string{fmt.Sprintf("Waking is off again after a restart, because %s overrides %s.", setting.from, path)}, nil
}

func leftForeign(path string) string {
	return fmt.Sprintf("Mesh left %s as it is, because it isn't what Mesh writes there.", path)
}

// deny turns waking off now and after a restart, for device and for every other
// card Mesh's files reach. device is empty when no card is known.
func (l *linkFiles) deny(ctx context.Context, device string) ([]string, error) {
	plan, err := l.planDeny(ctx)
	if err != nil {
		return nil, err
	}
	others, err := l.cardsOf(ctx, plan.files, device)
	if err != nil {
		return nil, err
	}
	// The files say which cards are concerned, so they stay until every card is
	// off. A failed run can be repeated in full.
	if err := l.turnOffAll(others, device); err != nil {
		return plan.notes, err
	}
	notes := plan.notes
	if len(others) != 0 {
		notes = append(notes, fmt.Sprintf("Waking is off for %s too.", strings.Join(others, ", ")))
	}
	if err := l.carryOut(ctx, plan); err != nil {
		return notes, err
	}
	return l.confirmOff(ctx, device, notes, plan)
}

type denyPlan struct {
	notes []string
	// files are the names of the .link files whose cards wake because of Mesh.
	files []string
	// remove and off are drop-ins to delete and to write with waking off.
	remove []string
	off    string
	// kept are .link files whose drop-in under Mesh's name isn't Mesh's.
	kept []string
}

func (l *linkFiles) planDeny(ctx context.Context) (denyPlan, error) {
	paths, err := filepath.Glob(filepath.Join(l.dirs[0], "*.link.d", dropInFile))
	if err != nil {
		return denyPlan{}, fmt.Errorf("list Mesh's link settings: %w", err)
	}
	var plan denyPlan
	hasOld := present(l.oldPath())
	for _, path := range paths {
		kind, err := inspectDropIn(path)
		if err != nil {
			return denyPlan{}, err
		}
		file := strings.TrimSuffix(filepath.Base(filepath.Dir(path)), ".d")
		if kind == dropInForeign {
			plan.notes = append(plan.notes, leftForeign(path))
			plan.kept = append(plan.kept, file)
			continue
		}
		if hasOld && file == oldLinkFile {
			continue
		}
		plan.remove = append(plan.remove, path)
		plan.files = append(plan.files, file)
	}
	if !hasOld {
		return plan, nil
	}
	setting, err := l.afterRestart(ctx, l.oldPath())
	if err != nil || !setting.on {
		return plan, err
	}
	plan.files = append(plan.files, oldLinkFile)
	version, err := l.version(ctx)
	if version >= dropInVersion && !slices.Contains(plan.kept, oldLinkFile) {
		plan.off = l.dropInPath(l.oldPath())
	}
	return plan, err
}

func (l *linkFiles) turnOffAll(others []string, device string) error {
	var failed []error
	if device != "" {
		others = append([]string{device}, others...)
	}
	for _, card := range others {
		if err := l.turnOff(card); err != nil {
			failed = append(failed, fmt.Errorf("turn waking off for %s: %w", card, err))
		}
	}
	return errors.Join(failed...)
}

func (l *linkFiles) carryOut(ctx context.Context, plan denyPlan) error {
	var failed []error
	if plan.off != "" {
		failed = append(failed, l.publish(plan.off, wakeOffContents))
	}
	for _, path := range plan.remove {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			failed = append(failed, fmt.Errorf("remove %s: %w", path, err))
		}
	}
	// Also without a change of its own: an earlier run may have failed here.
	return errors.Join(append(failed, l.reload(ctx))...)
}

// confirmOff reads what applies now. Waking that comes back because of a file
// under Mesh's name is a failure. A setting of the user's own is their choice.
func (l *linkFiles) confirmOff(ctx context.Context, device string, notes []string, plan denyPlan) ([]string, error) {
	for _, name := range append(plan.kept, oldLinkFile) {
		file := l.locate(name)
		if file == "" {
			continue
		}
		setting, err := l.afterRestart(ctx, file)
		if err != nil {
			return notes, err
		}
		if setting.on && (setting.from == l.oldPath() || filepath.Base(setting.from) == dropInFile) {
			return notes, fmt.Errorf("waking comes back at the next restart because of %s. Delete the line WakeOnLan=magic there to stop that", setting.from)
		}
	}
	if device == "" {
		return notes, nil
	}
	file, err := l.recorded(ctx, device)
	if err != nil || !present(file) {
		return notes, err
	}
	setting, err := l.afterRestart(ctx, file)
	if err != nil || !setting.on {
		return notes, err
	}
	return append(notes, fmt.Sprintf("Waking comes back at the next restart, because %s turns it on.", setting.from)), nil
}

// LeftSettings reports whether files keep waking on that only "mesh wake deny"
// takes back. It doesn't need root.
func LeftSettings() bool { return systemLinkFiles().leftSettings() }

func (l *linkFiles) leftSettings() bool {
	paths, _ := filepath.Glob(filepath.Join(l.dirs[0], "*.link.d", dropInFile))
	if present(l.oldPath()) {
		paths = append(paths, l.dropInPath(l.oldPath()))
	}
	return slices.ContainsFunc(paths, func(path string) bool {
		kind, err := inspectDropIn(path)
		return err != nil || kind != dropInOff
	})
}

// cardsOf finds the cards that the named .link files apply to, without device.
func (l *linkFiles) cardsOf(ctx context.Context, names []string, device string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	cards, err := l.cards()
	if err != nil {
		return nil, err
	}
	var found []string
	for _, card := range cards {
		if card == device {
			continue
		}
		file, err := l.recorded(ctx, card)
		if err != nil {
			return nil, err
		}
		if slices.Contains(names, filepath.Base(file)) {
			found = append(found, card)
		}
	}
	return found, nil
}

func (l *linkFiles) locate(name string) string {
	for _, dir := range l.dirs {
		if path := filepath.Join(dir, name); present(path) {
			return path
		}
	}
	return ""
}

func (l *linkFiles) publish(path, contents string) error {
	// 0755 root:root is what systemd's own tools create here, and the files
	// have to be readable for udev.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // G301: standard permissions for /etc/systemd/network
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	return writeRootFile(path, []byte(contents))
}

func inspectDropIn(path string) (dropInKind, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return dropInAbsent, nil
	}
	if err != nil {
		return dropInForeign, fmt.Errorf("inspect %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return dropInForeign, nil
	}
	contents, err := os.ReadFile(path) //nolint:gosec // Mesh's own name in systemd's directory
	if err != nil {
		return dropInForeign, fmt.Errorf("read %s: %w", path, err)
	}
	switch string(contents) {
	case wakeOnContents:
		return dropInOn, nil
	case wakeOffContents:
		return dropInOff, nil
	}
	return dropInForeign, nil
}

func present(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}
