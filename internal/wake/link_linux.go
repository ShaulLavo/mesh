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

	"golang.org/x/sys/unix"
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
# Asks for wake on magic packet.

[Link]
WakeOnLan=magic
`
	wakeOffContents = `# Managed by Mesh. Written by "mesh wake deny", replaced by "mesh wake allow".
# Asks for wake to stay off, although another file may turn it on.

[Link]
WakeOnLan=off
`
)

// earlierContents are former wordings of the two.
var earlierContents = []string{
	`# Managed by Mesh. Written by "mesh wake allow", removed by "mesh wake deny".
# Keeps wake on magic packet on across restarts.

[Link]
WakeOnLan=magic
`,
	`# Managed by Mesh. Written by "mesh wake deny", replaced by "mesh wake allow".
# Keeps wake off across restarts, although the file beside it turns it on.

[Link]
WakeOnLan=off
`,
	`# Managed by Mesh. Written by "mesh wake deny", replaced by "mesh wake allow".
# Keeps wake off across restarts, although another file turns it on.

[Link]
WakeOnLan=off
`,
}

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
	cards  func() ([]string, error)
	turnOn func(device string) error
	// turnOff fails when the card still wakes afterwards. undo brings back what
	// the card was set to.
	turnOff func(device string) (undo func() error, err error)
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
		cards: wakeableCards, turnOn: armWOL, turnOff: clearWOL,
	}
}

func (l *linkFiles) oldPath() string { return filepath.Join(l.dirs[0], oldLinkFile) }

func (l *linkFiles) dropInPath(name string) string {
	return filepath.Join(l.dirs[0], name+".d", dropInFile)
}

// allow turns waking on, now and for restarts, and returns what the user has to
// know. The card comes last, so it stays as it was when a file is in the way.
func (l *linkFiles) allow(ctx context.Context, device string) ([]string, error) {
	notes, err := l.storeAllowed(ctx, device)
	if err != nil {
		return nil, err
	}
	return notes, l.turnOn(device)
}

func (l *linkFiles) storeAllowed(ctx context.Context, device string) ([]string, error) {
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
	found, err := l.look(name)
	if err != nil {
		return nil, err
	}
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
		if err := l.stillFree(name); err != nil {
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
	undo, err := l.turnOffAll(cards)
	if err != nil {
		return notes, err
	}
	if err := l.storeDenied(ctx, files, undo); err != nil {
		return notes, err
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

// storeDenied calls undo when a new file is in the way before any was changed.
// Later, the cards stay off: the next run may not find them all any more.
func (l *linkFiles) storeDenied(ctx context.Context, files []findings, undo func() error) error {
	changed := false
	for _, file := range files {
		if len(file.foreign) != 0 {
			continue
		}
		err := l.stillFree(file.name)
		if err != nil && changed {
			return fmt.Errorf("%w. Waking is off now", err)
		}
		if err != nil {
			return errors.Join(err, undo())
		}
		contents := ""
		if len(file.others) != 0 {
			contents = wakeOffContents
		}
		if err := l.store(ctx, l.dropInPath(file.name), contents); err != nil {
			return err
		}
		changed = true
	}
	return nil
}

// stillFree looks again right before a change, because the cards take a while.
// Mesh's file would hide a new one of the same name, or uncover it.
func (l *linkFiles) stillFree(name string) error {
	found, err := l.look(name)
	if err != nil {
		return err
	}
	if len(found.foreign) != 0 {
		return changedMeanwhile(strings.Join(found.foreign, ", "))
	}
	return nil
}

// denied looks at every .link file whose cards may wake because of Mesh, and at
// the one of device.
func (l *linkFiles) denied(ctx context.Context, device string) ([]findings, error) {
	paths, err := l.ownPaths()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, path := range paths {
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
		found, err := l.look(name)
		if err != nil {
			return nil, err
		}
		if found.stored || len(found.foreign)+len(found.others) != 0 {
			files = append(files, found)
		}
	}
	return files, nil
}

func (l *linkFiles) turnOffAll(cards []string) (undo func() error, err error) {
	var failed []error
	var undos []func() error
	for _, card := range cards {
		undo, err := l.turnOff(card)
		if err != nil {
			failed = append(failed, fmt.Errorf("%s still wakes: %w", card, err))
			continue
		}
		undos = append(undos, undo)
	}
	undo = func() error {
		var failed []error
		for _, undo := range undos {
			failed = append(failed, undo())
		}
		return errors.Join(failed...)
	}
	return undo, errors.Join(failed...)
}

// LeftSettings reports whether there are files that "mesh wake deny" has to
// look at even without a wired card in use. It doesn't need root.
func LeftSettings() bool { return systemLinkFiles().leftSettings() }

func (l *linkFiles) leftSettings() bool {
	paths, err := l.ownPaths()
	// "mesh wake deny" then reports the error.
	return err != nil || len(paths) != 0 || exists(l.oldPath())
}

func (l *linkFiles) ownPaths() ([]string, error) {
	dropInDirs, err := pathsIn(l.dirs[0], ".link.d")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, dir := range dropInDirs {
		if path := filepath.Join(dir, dropInFile); exists(path) {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// pathsIn lists what dir holds with that ending. A name is never a pattern here:
// .link files can have brackets in theirs. Without such a directory there is
// nothing for systemd to read either.
func pathsIn(dir, suffix string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look for network files: %w", err)
	}
	var paths []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), suffix) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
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

func (l *linkFiles) look(name string) (findings, error) {
	found := findings{name: name}
	own := l.dropInPath(name)
	if _, err := os.Readlink(filepath.Dir(own)); err == nil {
		found.foreign = append(found.foreign, filepath.Dir(own))
	}
	paths, err := l.dropIns(name)
	if err != nil {
		return found, err
	}
	for _, path := range append(paths, l.locate(name)) {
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
	return found, nil
}

func (l *linkFiles) dropIns(name string) ([]string, error) {
	var paths []string
	for _, dir := range l.dirs {
		found, err := pathsIn(filepath.Join(dir, name+".d"), ".conf")
		if err != nil {
			return nil, err
		}
		paths = append(paths, found...)
	}
	return paths, nil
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
