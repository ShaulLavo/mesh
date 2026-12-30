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

// dropInVersion is the first systemd release that reads drop-ins for .link
// files.
const dropInVersion = 248

const (
	linkDir     = "/etc/systemd/network"
	volatileDir = "/run/systemd/network"
	dropInFile  = "90-mesh-wake.conf"
	// oldLinkFile is what earlier versions wrote. It replaced the .link file of
	// the card and may be the only place that decides the card's name now. Mesh
	// never changes or removes it.
	oldLinkFile = "90-mesh-wake.link"
	wakeKey     = "WakeOnLan"
)

// Mesh knows its own files by these exact bytes. A new wording has to keep the
// old one recognized.
const (
	wakeOnContents = `# Managed by Mesh. Written by "mesh wake allow", removed by "mesh wake deny".
# Keeps wake on magic packet on across restarts.

[Link]
WakeOnLan=magic
`
	wakeOffContents = `# Managed by Mesh. Written by "mesh wake deny", replaced by "mesh wake allow".
# Keeps wake off across restarts, although another file turns it on.

[Link]
WakeOnLan=off
`
)

// linkFiles stores the wake setting for restarts in a drop-in for systemd's
// .link file of a card. It adds one setting and never works out what systemd
// makes of all files together: as soon as another file has a say, Mesh names
// that file and leaves the answer open.
type linkFiles struct {
	// dirs are systemd's directories for .link files, the first one to win
	// first. Mesh writes only in dirs[0]. A restart empties volatile.
	dirs     []string
	volatile string
	version  func(context.Context) (int, error)
	// recorded is the .link file that applied when the card last appeared.
	recorded func(ctx context.Context, device string) (string, error)
	reload   func(context.Context) error
	// cards lists the wired cards that can wake on a magic packet.
	cards func() ([]string, error)
	// turnOff fails when the card still wakes afterwards.
	turnOff func(device string) error
}

func systemLinkFiles() *linkFiles {
	dirs := []string{linkDir, volatileDir, "/usr/local/lib/systemd/network", "/usr/lib/systemd/network"}
	// Usually /lib is a link to /usr/lib.
	if _, err := os.Readlink("/lib"); err != nil {
		dirs = append(dirs, "/lib/systemd/network")
	}
	return &linkFiles{
		dirs: dirs, volatile: volatileDir,
		version: systemdVersion, recorded: recordedLinkFile, reload: reloadUdevRules,
		cards: wakeableCards, turnOff: clearWOL,
	}
}

func (l *linkFiles) oldPath() string { return filepath.Join(l.dirs[0], oldLinkFile) }

func (l *linkFiles) dropInPath(name string) string {
	return filepath.Join(l.dirs[0], name+".d", dropInFile)
}

// allow stores that waking stays on and returns what the user has to know.
func (l *linkFiles) allow(ctx context.Context, device string) ([]string, error) {
	file, err := l.recorded(ctx, device)
	if err != nil {
		return nil, err
	}
	name := filepath.Base(file)
	if !strings.HasSuffix(name, ".link") {
		return []string{fmt.Sprintf("Warning: waking on %s ends with the next restart, because no systemd .link file applies to it.", device)}, nil
	}
	if l.locate(name) == "" {
		return []string{fmt.Sprintf("Warning: waking on %s ends with the next restart, because %s applied to it and is gone. Restart this machine and run mesh wake allow again.", device, file)}, nil
	}
	version, err := l.version(ctx)
	if err != nil {
		return nil, err
	}
	found := l.look(name)
	written := version >= dropInVersion && len(found.foreign) == 0
	if !written && len(found.foreign)+len(found.others) == 0 {
		return []string{fmt.Sprintf("Warning: waking on %s ends with the next restart. Keeping it on needs systemd %d or newer; this machine has %d.", device, dropInVersion, version)}, nil
	}
	cards := []string{device}
	if written {
		others, err := l.cardsOf(ctx, []string{name}, device)
		if err != nil {
			return nil, err
		}
		if err := l.store(ctx, l.dropInPath(name), wakeOnContents); err != nil {
			return nil, err
		}
		cards = append(cards, others...)
	}
	return l.allowNotes(name, cards, found), nil
}

func (l *linkFiles) allowNotes(name string, cards []string, found findings) []string {
	notes := found.foreignNotes()
	open := slices.Concat(found.foreign, found.others)
	slices.Sort(open)
	open = slices.Compact(open)
	switch {
	case len(open) != 0:
		notes = append(notes, fmt.Sprintf("Warning: waking is on now, but Mesh can't tell whether it is on for %s after a restart, because of %s. %s", strings.Join(cards, ", "), strings.Join(open, ", "), howToLook(cards)))
	case len(cards) > 1:
		notes = append(notes, fmt.Sprintf("Note: from the next restart, the setting also applies to %s, because %s is for them as well.", strings.Join(cards[1:], ", "), name))
	}
	if name != oldLinkFile {
		return notes
	}
	return append(notes, fmt.Sprintf("Note: %[1]s is from an earlier version of Mesh. Mesh leaves it in place, because the name %[2]s can depend on it. Before you remove it, make sure that you can reach this machine another way, and look at its other settings and at its drop-ins in %[1]s.d: the names and other settings of cards can depend on them.", l.oldPath(), cards[0]))
}

func howToLook(cards []string) string {
	return fmt.Sprintf("To see it then, run sudo ethtool %s: waking is on if the line Wake-on has a g.", cards[0])
}

// deny turns waking off now, for device and for every other card the files
// reach, and takes back what allow stored. device is empty when no card is
// known.
func (l *linkFiles) deny(ctx context.Context, device string) ([]string, error) {
	files, err := l.denied(ctx, device)
	if err != nil {
		return nil, err
	}
	var names, open, notes []string
	for _, file := range files {
		names = append(names, file.name)
		open = append(open, file.others...)
		notes = append(notes, file.foreignNotes()...)
	}
	cards, err := l.cardsOf(ctx, names, device)
	if err != nil {
		return notes, err
	}
	if len(cards) != 0 {
		notes = append(notes, fmt.Sprintf("Note: this also turns waking off for %s, because the same files are for them.", strings.Join(cards, ", ")))
	}
	if device != "" {
		cards = append([]string{device}, cards...)
	}
	// The files say which cards are concerned, so they stay until every card is
	// off. A failed run can then be repeated in full.
	if err := l.turnOffAll(cards); err != nil {
		return notes, err
	}
	for _, file := range files {
		if len(file.foreign) != 0 {
			continue
		}
		contents := ""
		if len(file.others) != 0 {
			contents = wakeOffContents
		}
		if err := l.store(ctx, l.dropInPath(file.name), contents); err != nil {
			return notes, err
		}
	}
	if len(open) == 0 {
		return notes, nil
	}
	if len(cards) == 0 {
		cards = []string{"CARD"}
	}
	return notes, fmt.Errorf("waking is off now, but Mesh can't tell whether it stays off after a restart, because of %s. To be sure, delete the %s lines there and run mesh wake deny again. Keep the other lines, because the names of cards can depend on them. %s%s", strings.Join(open, ", "), wakeKey, l.volatileAdvice(open), howToLook(cards))
}

// volatileAdvice is for files that are in the way even without a wake line.
func (l *linkFiles) volatileAdvice(files []string) string {
	if !slices.ContainsFunc(files, l.isVolatile) {
		return ""
	}
	return fmt.Sprintf("Files in %s are gone after a restart, so run mesh wake deny again then. ", l.volatile)
}

func (l *linkFiles) isVolatile(path string) bool { return strings.HasPrefix(path, l.volatile+"/") }

// denied looks at every .link file whose cards may wake because of Mesh, and at
// the one of device.
func (l *linkFiles) denied(ctx context.Context, device string) ([]findings, error) {
	var names []string
	for _, path := range l.ownPaths() {
		names = append(names, strings.TrimSuffix(filepath.Base(filepath.Dir(path)), ".d"))
	}
	if device != "" {
		file, err := l.recorded(ctx, device)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(file, ".link") {
			names = append(names, filepath.Base(file))
		}
	}
	names = append(names, oldLinkFile)
	slices.Sort(names)
	var files []findings
	for _, name := range slices.Compact(names) {
		found := l.look(name)
		if found.stored || len(found.foreign)+len(found.others) != 0 {
			files = append(files, found)
		}
	}
	return files, nil
}

func (l *linkFiles) turnOffAll(cards []string) error {
	var failed []error
	for _, card := range cards {
		if err := l.turnOff(card); err != nil {
			failed = append(failed, fmt.Errorf("%s still wakes: %w", card, err))
		}
	}
	return errors.Join(failed...)
}

// LeftSettings reports whether there are files that "mesh wake deny" has to
// look at even without a wired card in use. It doesn't need root.
func LeftSettings() bool { return systemLinkFiles().leftSettings() }

func (l *linkFiles) leftSettings() bool {
	return len(l.ownPaths()) != 0 || exists(l.oldPath())
}

func (l *linkFiles) ownPaths() []string {
	// The pattern is fixed, and only a malformed one is an error.
	paths, _ := filepath.Glob(l.dropInPath("*.link"))
	return paths
}

// findings are what Mesh sees beside a .link file.
type findings struct {
	name string
	// stored says that Mesh's drop-in is there.
	stored bool
	// foreign has the name of Mesh's drop-in, but isn't Mesh's. Mesh changes
	// nothing then: its file would overwrite or hide this one.
	foreign []string
	// others have a say in waking, or are gone after a restart.
	others []string
}

func (f findings) foreignNotes() []string {
	if len(f.foreign) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("Note: Mesh changed nothing for %s, because %s isn't what Mesh writes under that name.", f.name, strings.Join(f.foreign, ", "))}
}

func (l *linkFiles) look(name string) findings {
	found := findings{name: name}
	own := l.dropInPath(name)
	if _, err := os.Readlink(filepath.Dir(own)); err == nil {
		found.foreign = append(found.foreign, filepath.Dir(own))
	}
	paths := []string{l.locate(name)}
	for _, dir := range l.dirs {
		dropIns, _ := filepath.Glob(filepath.Join(dir, name+".d", "*.conf"))
		paths = append(paths, dropIns...)
	}
	for _, path := range paths {
		mine := filepath.Base(path) == dropInFile && isMesh(path)
		if mine && path == own {
			found.stored = true
			continue
		}
		if filepath.Base(path) == dropInFile && !mine {
			found.foreign = append(found.foreign, path)
		}
		if l.isVolatile(path) || saysWake(path) {
			found.others = append(found.others, path)
		}
	}
	// Mesh doesn't touch its own file then either: that could uncover the other.
	if found.stored && len(found.foreign) != 0 {
		found.others = append(found.others, own)
	}
	return found
}

// saysWake is true for a comment as well. It only has to miss nothing.
func saysWake(path string) bool {
	if path == "" {
		return false
	}
	contents, err := os.ReadFile(path) //nolint:gosec // a file that systemd itself reads
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	return err != nil || bytes.Contains(contents, []byte(wakeKey))
}

func (l *linkFiles) locate(name string) string {
	for _, dir := range l.dirs {
		if path := filepath.Join(dir, name); exists(path) {
			return path
		}
	}
	return ""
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

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
