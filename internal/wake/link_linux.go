package wake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// systemd releases Mesh depends on.
const (
	// dropInVersion is the first release that reads drop-ins for .link files.
	dropInVersion = 248
	// dryRunVersion is the first release whose "udevadm test-builtin" only
	// answers. Older ones apply the settings to the running card.
	dryRunVersion = 256
)

const (
	dropInFile = "90-mesh-wake.conf"
	// oldLinkFile is what earlier versions wrote. It replaced the .link file of
	// the card and carried a copy of its settings, the card's name among them.
	oldLinkFile = "90-mesh-wake.link"
	wakeSetting = "WakeOnLan=magic"
)

const dropInContents = `# Managed by Mesh. Written by "mesh wake allow", removed by "mesh wake deny".
# Keeps wake on magic packet on across restarts.

[Link]
` + wakeSetting + "\n"

// bootLink is what systemd does with a card when it appears.
type bootLink struct {
	file    string
	dropIns []string
	// name is empty when it can't be told.
	name string
	// asked says that systemd evaluated its current files. Otherwise only the
	// file that applied when the card last appeared is known.
	asked bool
}

// linkFiles keeps wake on magic packet across restarts through systemd's .link
// files. Mesh adds its one setting in a drop-in, so the settings of others, and
// with them the card's name, stay where they are.
type linkFiles struct {
	dir      string
	version  func(context.Context) (int, error)
	recorded func(ctx context.Context, device string) (string, error)
	// atBoot asks systemd, as if hidden didn't exist.
	atBoot func(ctx context.Context, device, hidden string) (bootLink, error)
	reload func(context.Context) error
	device func(mac string) (string, error)
	// cards lists the wired cards that can wake on a magic packet.
	cards func() ([]string, error)
}

func systemLinkFiles() *linkFiles {
	return &linkFiles{
		dir: "/etc/systemd/network", version: systemdVersion, recorded: recordedLinkFile,
		atBoot: linkAtBoot, reload: reloadUdevRules, device: deviceForMAC, cards: wakeableCards,
	}
}

func (l *linkFiles) oldPath() string { return filepath.Join(l.dir, oldLinkFile) }

func (l *linkFiles) dropInPath(file string) string {
	return filepath.Join(l.dir, filepath.Base(file)+".d", dropInFile)
}

func (l *linkFiles) dropIns() ([]string, error) {
	paths, err := filepath.Glob(filepath.Join(l.dir, "*.link.d", dropInFile))
	if err != nil {
		return nil, fmt.Errorf("list Mesh's link settings: %w", err)
	}
	return paths, nil
}

// next tells which file applies to the card the next time it appears.
func (l *linkFiles) next(ctx context.Context, device, hidden string) (bootLink, error) {
	version, err := l.version(ctx)
	if err != nil {
		return bootLink{}, err
	}
	if version >= dryRunVersion {
		link, err := l.atBoot(ctx, device, hidden)
		if err == nil || ctx.Err() != nil {
			return link, err
		}
	}
	file, err := l.recorded(ctx, device)
	return bootLink{file: file}, err
}

// persists reports whether the card still wakes after a restart.
func (l *linkFiles) persists(ctx context.Context, mac, device string) (bool, error) {
	version, err := l.version(ctx)
	if err != nil {
		return false, err
	}
	link, err := l.next(ctx, device, "")
	if err != nil || link.file == "" {
		return false, err
	}
	if link.file == l.oldPath() {
		return l.oldFileArms(mac)
	}
	dropIn := l.dropInPath(link.file)
	if link.asked {
		return slices.Contains(link.dropIns, dropIn), nil
	}
	_, err = os.Stat(dropIn)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", dropIn, err)
	}
	return version >= dropInVersion, nil
}

// persist makes wake on magic packet last across restarts where systemd can do
// that, and returns what the user has to know. Every step can be repeated: an
// interrupted run is completed by the next one.
func (l *linkFiles) persist(ctx context.Context, device string) ([]string, error) {
	version, err := l.version(ctx)
	if err != nil {
		return nil, err
	}
	old, err := l.judgeOldFile(ctx, version)
	if err != nil {
		return nil, err
	}
	var notes []string
	if old.kept != "" {
		notes = append(notes, fmt.Sprintf("Mesh left %s in place, because %s. To remove it yourself, delete it and restart this machine while you can also reach it another way.", l.oldPath(), old.kept))
	}
	hidden := ""
	if old.exists && old.kept == "" {
		hidden = l.oldPath()
	}
	link, err := l.next(ctx, device, hidden)
	if err != nil {
		return notes, err
	}
	switch {
	case link.file == l.oldPath() && old.exists:
		return notes, nil
	case link.file == l.oldPath():
		return append(notes, "Restart this machine and run mesh wake allow again to keep waking on: systemd still remembers a file that is gone."), nil
	case version < dropInVersion:
		return append(notes, fmt.Sprintf("Keeping waking on across restarts needs systemd %d or newer; %s.", dropInVersion, describeVersion(version))), nil
	case !strings.HasSuffix(link.file, ".link"):
		return append(notes, fmt.Sprintf("Mesh can't keep waking on across restarts, because no systemd .link file applies to %s.", device)), nil
	}
	if err := l.publish(ctx, link.file, hidden); err != nil {
		return notes, err
	}
	others, err := l.reached(ctx, link.file, device)
	if err != nil {
		return notes, err
	}
	if len(others) != 0 {
		notes = append(notes, fmt.Sprintf("From the next restart, waking is also on for %s, because %s applies to it as well.", strings.Join(others, ", "), link.file))
	}
	return notes, nil
}

func describeVersion(version int) string {
	if version == 0 {
		return "this machine has no udevadm"
	}
	return fmt.Sprintf("this machine has %d", version)
}

// publish writes the drop-in before it removes anything, so that waking stays
// on whenever this is interrupted.
func (l *linkFiles) publish(ctx context.Context, file, replaced string) error {
	dropIn := l.dropInPath(file)
	// 0755 root:root is what systemd's own tools create here, and the files
	// have to be readable for udev.
	if err := os.MkdirAll(filepath.Dir(dropIn), 0o755); err != nil { //nolint:gosec // G301: standard permissions for /etc/systemd/network
		return fmt.Errorf("create %s: %w", filepath.Dir(dropIn), err)
	}
	if err := writeRootFile(dropIn, []byte(dropInContents)); err != nil {
		return err
	}
	stale, err := l.dropIns()
	if err != nil {
		return err
	}
	stale = slices.DeleteFunc(stale, func(path string) bool { return path == dropIn })
	if replaced != "" {
		stale = append(stale, replaced)
	}
	if err := removeFiles(stale); err != nil {
		return err
	}
	return l.reload(ctx)
}

// forget removes what persist wrote. It returns the other cards that would have
// kept waking because of it.
func (l *linkFiles) forget(ctx context.Context, device string) (others, notes []string, err error) {
	version, err := l.version(ctx)
	if err != nil {
		return nil, nil, err
	}
	dropIns, err := l.dropIns()
	if err != nil {
		return nil, nil, err
	}
	for _, dropIn := range dropIns {
		reached, err := l.reached(ctx, strings.TrimSuffix(filepath.Dir(dropIn), ".d"), device)
		if err != nil {
			return nil, nil, err
		}
		others = append(others, reached...)
	}
	old, err := l.judgeOldFile(ctx, version)
	if err != nil {
		return nil, nil, err
	}
	written := dropIns
	if old.exists && old.kept == "" {
		written = append(written, l.oldPath())
	}
	if len(written) != 0 {
		if err := removeFiles(written); err != nil {
			return nil, nil, err
		}
		if err := l.reload(ctx); err != nil {
			return nil, nil, err
		}
	}
	if old.kept != "" && old.arms {
		notes = append(notes, fmt.Sprintf("Mesh left %s in place, because %s. It turns waking on again at every restart. To stop that, delete only the line %s from it.", l.oldPath(), old.kept, wakeSetting))
	}
	return others, notes, nil
}

// reached lists the other cards that a drop-in for file applies to.
func (l *linkFiles) reached(ctx context.Context, file, device string) ([]string, error) {
	cards, err := l.cards()
	if err != nil {
		return nil, err
	}
	var reached []string
	for _, card := range cards {
		if card == device {
			continue
		}
		link, err := l.next(ctx, card, "")
		if err != nil {
			return nil, err
		}
		if link.file != "" && filepath.Base(link.file) == filepath.Base(file) {
			reached = append(reached, card)
		}
	}
	return reached, nil
}

// oldFile is the verdict on a file from an earlier version. It may be the only
// place that still names the card, so it goes only when systemd says that the
// card keeps its name without it.
type oldFile struct {
	exists, arms bool
	// kept is why the file has to stay; empty means that it can go.
	kept string
}

func (l *linkFiles) judgeOldFile(ctx context.Context, version int) (oldFile, error) {
	contents, err := os.ReadFile(l.oldPath())
	if errors.Is(err, os.ErrNotExist) {
		return oldFile{}, nil
	}
	if err != nil {
		return oldFile{}, fmt.Errorf("read %s: %w", l.oldPath(), err)
	}
	lines := settingLines(contents)
	old := oldFile{exists: true, arms: slices.Contains(lines, wakeSetting)}
	old.kept, err = l.reasonToKeep(ctx, version, lines)
	return old, err
}

func (l *linkFiles) reasonToKeep(ctx context.Context, version int, lines []string) (string, error) {
	mac, single := matchedMAC(lines)
	if !single {
		return "it was edited by hand", nil
	}
	device, err := l.device(mac)
	if err != nil {
		return fmt.Sprintf("the network card it was written for (%s) isn't there now", mac), nil //nolint:nilerr // an absent card is an answer here
	}
	if version < dryRunVersion {
		return fmt.Sprintf("only systemd %d or newer can tell which name %s gets without it; %s", dryRunVersion, device, describeVersion(version)), nil
	}
	link, err := l.atBoot(ctx, device, l.oldPath())
	if ctx.Err() != nil {
		return "", fmt.Errorf("ask systemd about %s: %w", device, ctx.Err())
	}
	if err != nil || link.name == "" || link.file == "" {
		return fmt.Sprintf("systemd doesn't tell which name %s gets without it", device), nil //nolint:nilerr // no answer means that the file stays
	}
	if link.name != device {
		return fmt.Sprintf("this machine uses the network card as %s now, and without the file the card would be named %s at the next restart", device, link.name), nil
	}
	added, err := l.addedLines(lines, mac, link)
	if err != nil {
		return "", err
	}
	if len(added) != 0 {
		return fmt.Sprintf("it holds settings that %s doesn't have (%s)", link.file, strings.Join(added, ", ")), nil
	}
	return "", nil
}

// addedLines finds what neither Mesh nor the files behind it put into the old
// file. Mesh used to copy whole lines, so whole lines are compared.
func (l *linkFiles) addedLines(lines []string, mac string, link bootLink) ([]string, error) {
	known := []string{"[Match]", "MACAddress=" + mac, "[Link]", wakeSetting}
	for _, path := range append([]string{link.file}, link.dropIns...) {
		contents, err := os.ReadFile(path) //nolint:gosec // a file that systemd itself reads for this card
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		known = append(known, settingLines(contents)...)
	}
	added := slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return slices.Contains(known, line) })
	own, err := filepath.Glob(filepath.Join(l.oldPath()+".d", "*.conf"))
	if err != nil {
		return nil, fmt.Errorf("list drop-ins of %s: %w", l.oldPath(), err)
	}
	return append(added, own...), nil
}

// oldFileArms reports whether the old file turns on waking for this card.
func (l *linkFiles) oldFileArms(mac string) (bool, error) {
	contents, err := os.ReadFile(l.oldPath())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", l.oldPath(), err)
	}
	lines := settingLines(contents)
	named := slices.ContainsFunc(lines, func(line string) bool { return strings.EqualFold(line, "MACAddress="+mac) })
	return named && slices.Contains(lines, wakeSetting), nil
}

func matchedMAC(lines []string) (string, bool) {
	var macs []string
	for _, line := range lines {
		if mac, found := strings.CutPrefix(line, "MACAddress="); found {
			macs = append(macs, mac)
		}
	}
	if len(macs) != 1 {
		return "", false
	}
	_, err := parseMAC(macs[0])
	return macs[0], err == nil
}

// settingLines returns the trimmed lines that are neither empty nor comments.
func settingLines(contents []byte) []string {
	var lines []string
	for line := range bytes.Lines(contents) {
		text := string(bytes.TrimSpace(line))
		if text == "" || text[0] == '#' || text[0] == ';' {
			continue
		}
		lines = append(lines, text)
	}
	return lines
}

func removeFiles(paths []string) error {
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}
	return nil
}
