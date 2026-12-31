package wake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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
	cards    func() ([]wiredCard, error)
	// turnOn and turnOff read the card back, and their errors say what they read.
	turnOn, turnOff func(device string) error
}

func systemLinkFiles() *linkFiles {
	dirs := []string{linkDir, volatileDir, "/usr/local/lib/systemd/network", "/usr/lib/systemd/network"}
	// Usually /lib is a link to /usr/lib.
	if _, err := os.Readlink("/lib"); err != nil {
		dirs = append(dirs, "/lib/systemd/network")
	}
	for i, dir := range dirs {
		dirs[i] = systemRoot + dir
	}
	return &linkFiles{
		dirs: dirs, volatile: systemRoot + volatileDir,
		version: systemdVersion, recorded: recordedLinkFile, reload: reloadUdevRules,
		cards: wiredCards, turnOn: turnWOLOn, turnOff: turnWOLOff,
	}
}

func (l *linkFiles) oldPath() string { return filepath.Join(l.dirs[0], oldLinkFile) }

func (l *linkFiles) dropInPath(name string) string {
	return filepath.Join(l.dirs[0], name+".d", dropInFile)
}

// says reads Mesh's drop-in for a .link file. Error texts depend on what is
// there, not on what Mesh meant to write.
func (l *linkFiles) says(name, contents string) bool {
	found, err := os.ReadFile(l.dropInPath(name)) //nolint:gosec // Mesh's own name in systemd's directory
	return err == nil && string(found) == contents
}

// allow turns waking on, for restarts and now, and returns what the user has to
// know. The card comes last, so it stays as it was when a file is in the way.
func (l *linkFiles) allow(ctx context.Context, device string) ([]string, error) {
	file, err := l.recorded(ctx, device)
	noUdev := errors.Is(err, exec.ErrNotFound)
	if err != nil && !noUdev {
		return nil, err
	}
	notes := []string{fmt.Sprintf("Warning: Mesh can't tell whether waking is on for %s after a restart, because udevadm is missing.", device)}
	if !noUdev {
		notes, err = l.storeAllowed(ctx, device, file)
	}
	if err == nil || noUdev {
		err = l.turnOn(device)
	}
	if err == nil {
		return notes, nil
	}
	if name := filepath.Base(file); l.says(name, wakeOnContents) {
		err = fmt.Errorf("%w. %s asks for waking on after a restart; run mesh wake deny to take that back", err, l.dropInPath(name))
	}
	return nil, err
}

func (l *linkFiles) storeAllowed(ctx context.Context, device, file string) ([]string, error) {
	name := filepath.Base(file)
	if !strings.HasSuffix(name, ".link") {
		return []string{fmt.Sprintf("Warning: waking on %s ends with the next restart, because no systemd .link file applies to it.", device)}, nil
	}
	active, err := l.locate(name)
	if err != nil {
		return nil, err
	}
	if active == "" {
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
	if len(found.foreign) != 0 {
		return l.allowNotes(name, []string{device}, found), nil
	}
	if version < dropInVersion && len(found.others) != 0 {
		return l.allowNotes(name, []string{device}, found), nil
	}
	if version < dropInVersion {
		return []string{fmt.Sprintf("Warning: waking on %s ends with the next restart. Keeping it on needs systemd %d or newer; this machine has %d.", device, dropInVersion, version)}, nil
	}
	others, err := l.cardsOf(ctx, []string{name}, device)
	if err != nil {
		return nil, err
	}
	found, err = l.store(name, wakeOnContents)
	if err != nil {
		return nil, err
	}
	if err := l.reload(ctx); err != nil {
		return nil, fmt.Errorf("%s was left as it was: %w", device, err)
	}
	return l.allowNotes(name, append([]string{device}, others...), found), nil
}

func (l *linkFiles) allowNotes(name string, cards []string, found findings) []string {
	notes := found.foreignNotes()
	open := slices.Concat(found.foreign, found.others)
	slices.Sort(open)
	open = slices.Compact(open)
	switch {
	case len(open) != 0:
		notes = append(notes, fmt.Sprintf("Warning: waking is on now, but Mesh can't tell whether it is on for %s after a restart, because of %s. %s", strings.Join(cards, ", "), strings.Join(open, ", "), howToLook(cards[0], "on if the line Wake-on has a g and no s")))
	case len(cards) > 1:
		notes = append(notes, fmt.Sprintf("Note: from the next restart, the setting also applies to %s, because %s is for them as well.", strings.Join(cards[1:], ", "), name))
	}
	if name != oldLinkFile {
		return notes
	}
	return append(notes, fmt.Sprintf("Note: %[1]s is from an earlier version of Mesh. Mesh leaves it in place, because the name %[2]s can depend on it. Before you remove it, make sure that you can reach this machine another way, and look at its other settings and at its drop-ins in %[1]s.d: the names and other settings of cards can depend on them.", l.oldPath(), cards[0]))
}

// howToLook ends with what the letters mean. An s stands for SecureOn: with it, a
// card wants a password that Mesh doesn't send, but can still wake.
func howToLook(card, meaning string) string {
	return fmt.Sprintf("To see it then, run sudo ethtool %s: waking is %s.", card, meaning)
}

// deny turns waking off, for restarts and now, for device and for every other
// card the files reach. device is empty when no card is known.
//
// The files change first and the cards last, so nothing has to be put back.
// Until every card is off, each drop-in stays and says off: it is the only
// record of the cards for the next run.
func (l *linkFiles) deny(ctx context.Context, device string) ([]string, error) {
	looked, err := l.denied(ctx, device)
	if err != nil {
		return nil, err
	}
	files := slices.DeleteFunc(slices.Clone(looked), findings.nothing)
	var names []string
	for _, file := range files {
		names = append(names, file.name)
	}
	others, err := l.cardsOf(ctx, names, device)
	if err != nil {
		return nil, err
	}
	cards := others
	if device != "" {
		cards = append([]string{device}, others...)
	}
	if err := l.storeOff(ctx, files); err != nil {
		return nil, err
	}
	if err := l.turnOffAll(cards); err != nil {
		return nil, err
	}
	notes, err := l.cleanUp(looked, cards)
	switch {
	case len(cards) == 0:
		notes = append(notes, NoCardNote)
	case device == "":
		notes = append(notes, fmt.Sprintf("Note: Mesh found no wired network card in use. What Mesh stored before is for %s, so waking is off there now.", strings.Join(others, ", ")))
	case len(others) != 0:
		notes = append(notes, fmt.Sprintf("Note: this also turned waking off for %s, because the same files are for them.", strings.Join(others, ", ")))
	}
	return notes, err
}

// storeOff leaves out the files where something that isn't Mesh's has the name
// of its drop-in.
func (l *linkFiles) storeOff(ctx context.Context, files []findings) error {
	var stored []string
	var err error
	for _, file := range files {
		if err != nil || len(file.foreign) != 0 {
			continue
		}
		_, err = l.store(file.name, wakeOffContents)
		if l.says(file.name, wakeOffContents) {
			stored = append(stored, l.dropInPath(file.name))
		}
	}
	if err == nil && len(stored) != 0 {
		err = l.reload(ctx)
	}
	switch {
	case err == nil:
		return nil
	case len(stored) == 0:
		return fmt.Errorf("%w. No card was changed", err)
	}
	return fmt.Errorf("%w. No card was changed, but these files ask for waking to stay off after a restart: %s", err, strings.Join(stored, ", "))
}

// turnOffAll tries every card, also after a failure.
func (l *linkFiles) turnOffAll(cards []string) error {
	var failed []error
	var off []string
	for _, card := range cards {
		if err := l.turnOff(card); err != nil {
			failed = append(failed, err)
			continue
		}
		off = append(off, card)
	}
	if len(failed) != 0 && len(off) != 0 {
		failed = append(failed, fmt.Errorf("waking is off for %s", strings.Join(off, ", ")))
	}
	return errors.Join(failed...)
}

// cleanUp removes each of Mesh's drop-ins that nothing else makes necessary. The
// look here alone decides, also for the files that had nothing in them at first:
// something may have been saved there since. udev isn't told: until it reads the files again it
// goes on with "off", which is what the user asked for.
func (l *linkFiles) cleanUp(looked []findings, cards []string) (notes []string, err error) {
	var open []string
	var failed []error
	for _, before := range looked {
		name := before.name
		found, err := l.look(name)
		if err == nil && found.stored && len(found.foreign)+len(found.others) == 0 {
			err = remove(l.dropInPath(name))
		}
		if err != nil {
			failed = append(failed, err)
			continue
		}
		notes = append(notes, found.foreignNotes()...)
		open = append(open, found.others...)
	}
	return notes, l.leftOpen(cards, open, errors.Join(failed...))
}

// leftOpen is the error for what cleanUp could not settle. It says of the cards
// only what was read from them.
func (l *linkFiles) leftOpen(cards, files []string, failed error) error {
	now := ""
	if len(cards) != 0 {
		now = fmt.Sprintf("waking is off now for %s, but ", strings.Join(cards, ", "))
	}
	if failed != nil {
		failed = fmt.Errorf("%sMesh could not clean up its files: %w. Run mesh wake deny again", now, failed)
	}
	if len(files) == 0 {
		return failed
	}
	return errors.Join(failed, fmt.Errorf("%sMesh can't tell whether waking is off after a restart, because of %s. To be sure, delete the %s lines there and run mesh wake deny again. Keep the other lines, because the names of cards can depend on them. %s%s",
		now, strings.Join(files, ", "), wakeKey, l.volatileAdvice(files), howToLook(append(cards, "CARD")[0], "off if the line Wake-on has neither a g nor an s")))
}

// volatileAdvice is for files that are in the way even without a wake line.
func (l *linkFiles) volatileAdvice(files []string) string {
	if !slices.ContainsFunc(files, l.isVolatile) {
		return ""
	}
	return fmt.Sprintf("Files in %s are gone after a restart, so run mesh wake deny again then. ", l.volatile)
}

func (l *linkFiles) isVolatile(path string) bool { return strings.HasPrefix(path, l.volatile+"/") }

// store writes Mesh's drop-in for a .link file. It looks at all directories again
// right before the change: Mesh's file would hide a new one of the same name. The
// findings are from that look.
func (l *linkFiles) store(name, contents string) (found findings, err error) {
	err = store(l.dropInPath(name), contents, func() error {
		found, err = l.look(name)
		if err != nil {
			return err
		}
		if len(found.foreign) != 0 {
			return changedMeanwhile(strings.Join(found.foreign, ", "))
		}
		return nil
	})
	return found, err
}

// denied looks at every .link file whose cards may wake because of Mesh, and at
// the one of device.
func (l *linkFiles) denied(ctx context.Context, device string) ([]findings, error) {
	names, err := l.ownNames()
	if err != nil {
		return nil, err
	}
	var file string
	var noUdev error
	if device != "" {
		file, err = l.recorded(ctx, device)
	}
	if errors.Is(err, exec.ErrNotFound) {
		noUdev, err = err, nil
	}
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(file, ".link") {
		names = append(names, filepath.Base(file))
	}
	files, err := l.lookAll(append(names, oldLinkFile))
	// Without files there is nothing that udev has to be asked about.
	if err == nil && slices.ContainsFunc(files, func(file findings) bool { return !file.nothing() }) {
		err = noUdev
	}
	return files, err
}

// ownNames lists the .link files that have Mesh's drop-in.
func (l *linkFiles) ownNames() ([]string, error) {
	paths, err := l.ownPaths()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, path := range paths {
		names = append(names, strings.TrimSuffix(filepath.Base(filepath.Dir(path)), ".d"))
	}
	return names, nil
}

func (l *linkFiles) lookAll(names []string) ([]findings, error) {
	slices.Sort(names)
	var files []findings
	for _, name := range slices.Compact(names) {
		found, err := l.look(name)
		if err != nil {
			return nil, err
		}
		files = append(files, found)
	}
	return files, nil
}

// LeftSettings reports whether there are files that "mesh wake deny" has to
// look at even without a wired card in use. It doesn't need root.
func LeftSettings() bool { return systemLinkFiles().leftSettings() }

func (l *linkFiles) leftSettings() bool {
	paths, err := l.ownPaths()
	old, oldErr := exists(l.oldPath())
	// "mesh wake deny" then looks with root rights and reports the error.
	return err != nil || oldErr != nil || len(paths) != 0 || old
}

func (l *linkFiles) ownPaths() ([]string, error) {
	dropInDirs, err := pathsIn(l.dirs[0], ".link.d")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, dir := range dropInDirs {
		path := filepath.Join(dir, dropInFile)
		found, err := exists(path)
		if err != nil {
			return nil, err
		}
		if found {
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

// nothing says that Mesh has nothing to do or to say here.
func (f findings) nothing() bool { return !f.stored && len(f.foreign)+len(f.others) == 0 }

func (f findings) foreignNotes() []string {
	if len(f.foreign) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("Note: Mesh changed nothing for %s, because %s isn't what Mesh writes under that name.", f.name, strings.Join(f.foreign, ", "))}
}

func (l *linkFiles) look(name string) (findings, error) {
	found := findings{name: name}
	own := l.dropInPath(name)
	linked, linkErr := isLink(filepath.Dir(own))
	paths, pathsErr := l.dropIns(name)
	active, activeErr := l.locate(name)
	if err := errors.Join(linkErr, pathsErr, activeErr); err != nil {
		return found, err
	}
	if linked {
		found.foreign = append(found.foreign, filepath.Dir(own))
	}
	for _, path := range append(paths, active) {
		l.sort(path, own, &found)
	}
	// Mesh doesn't touch its own file then either: that could uncover the other.
	if found.stored && len(found.foreign) != 0 {
		found.others = append(found.others, own)
	}
	return found, nil
}

func (l *linkFiles) sort(path, own string, found *findings) {
	hasMeshsName := filepath.Base(path) == dropInFile
	mine := hasMeshsName && isMesh(path)
	if mine && path == own {
		found.stored = true
		return
	}
	if hasMeshsName && !mine {
		found.foreign = append(found.foreign, path)
	}
	if l.isVolatile(path) || saysWake(path) {
		found.others = append(found.others, path)
	}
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

func (l *linkFiles) locate(name string) (string, error) {
	for _, dir := range l.dirs {
		path := filepath.Join(dir, name)
		found, err := exists(path)
		if err != nil {
			return "", err
		}
		if found {
			return path, nil
		}
	}
	return "", nil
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
	var old []string
	if slices.Contains(names, oldLinkFile) {
		old, err = l.oldAddresses()
	}
	if err != nil {
		return nil, err
	}
	var found []string
	for _, card := range cards {
		if card.name == device {
			continue
		}
		file, err := l.recorded(ctx, card.name)
		if err != nil {
			return nil, err
		}
		// Until the restart after it was written, udev doesn't name the old file.
		if slices.Contains(old, card.mac) || slices.Contains(names, filepath.Base(file)) {
			found = append(found, card.name)
		}
	}
	return found, nil
}

// oldAddresses lists the cards that the file of an earlier version is for.
func (l *linkFiles) oldAddresses() ([]string, error) {
	contents, err := os.ReadFile(l.oldPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read the network file of an earlier version: %w", err)
	}
	var addresses []string
	matching := false
	for line := range strings.Lines(strings.ToLower(string(contents))) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			// In [Link], the same key gives a card a new address.
			matching = line == "[match]"
		}
		key, value, _ := strings.Cut(line, "=")
		if matching && strings.TrimSpace(key) == "macaddress" {
			addresses = append(addresses, strings.Fields(value)...)
		}
	}
	return addresses, nil
}

func exists(path string) (bool, error) {
	info, err := lookup(path)
	return info != nil, err
}

func isLink(path string) (bool, error) {
	info, err := lookup(path)
	return info != nil && info.Mode()&os.ModeSymlink != 0, err
}

// lookup returns nothing for a path that isn't there. Any other failed lookup is
// an error, because it can hide a file that turns waking on.
func lookup(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look for network files: %w", err)
	}
	return info, nil
}
