package wake

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// linkSetting is the wake setting that systemd ends up with.
type linkSetting struct {
	on bool
	// from is the file that decided it, empty when none sets it.
	from string
}

// afterRestart reads file and its drop-ins the way systemd does. Drop-ins come
// from all directories and are read by name. Of two with the same name only the
// one in the earlier directory counts, so an empty file or a link to /dev/null
// hides the later one.
func (l *linkFiles) afterRestart(ctx context.Context, file string) (linkSetting, error) {
	version, err := l.version(ctx)
	if err != nil {
		return linkSetting{}, err
	}
	paths := []string{file}
	if version >= dropInVersion {
		paths = append(paths, l.dropInsOf(file)...)
	}
	var setting linkSetting
	for _, path := range paths {
		contents, err := os.ReadFile(path) //nolint:gosec // a file that systemd itself reads for this card
		if err != nil {
			return linkSetting{}, fmt.Errorf("read %s: %w", path, err)
		}
		on := wakeValue(string(contents), setting.on)
		if on != setting.on {
			setting = linkSetting{on: on, from: path}
		}
	}
	return setting, nil
}

func (l *linkFiles) dropInsOf(file string) []string {
	byName := map[string]string{}
	for _, dir := range l.dirs {
		// Glob fails only for a malformed pattern, never for a missing directory.
		paths, _ := filepath.Glob(filepath.Join(dir, filepath.Base(file)+".d", "*.conf"))
		for _, path := range paths {
			name := filepath.Base(path)
			if !strings.HasPrefix(name, ".") {
				byName[name] = cmp.Or(byName[name], path)
			}
		}
	}
	var paths []string
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		paths = append(paths, byName[name])
	}
	return paths
}

// wakeValue applies one file's WakeOnLan= lines to on. systemd adds the modes
// of several lines up; "off" and an empty value start over.
func wakeValue(contents string, on bool) bool {
	section := ""
	for _, line := range logicalLines(contents) {
		if strings.HasPrefix(line, "[") {
			section = line
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found || section != "[Link]" || strings.TrimSpace(key) != "WakeOnLan" {
			continue
		}
		modes := strings.Fields(value)
		if len(modes) == 0 || slices.Equal(modes, []string{"off"}) {
			on = false
			continue
		}
		on = on || slices.Contains(modes, "magic")
	}
	return on
}

// logicalLines joins lines that end in a backslash with the next one. Comments
// are left out, also between two joined lines.
func logicalLines(contents string) []string {
	var lines []string
	joined := ""
	for line := range strings.Lines(strings.TrimPrefix(contents, "\ufeff")) {
		text := strings.TrimSpace(line)
		if strings.HasPrefix(text, "#") || strings.HasPrefix(text, ";") {
			continue
		}
		line = strings.TrimRight(line, "\r\n")
		if slashes := len(line) - len(strings.TrimRight(line, `\`)); slashes%2 == 1 {
			joined += line[:len(line)-1] + " "
			continue
		}
		lines = append(lines, strings.TrimSpace(joined+line))
		joined = ""
	}
	return append(lines, strings.TrimSpace(joined))
}
