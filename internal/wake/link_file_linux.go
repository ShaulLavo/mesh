package wake

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// vendorLinkDirs are the other directories systemd reads .link files from, in
// falling priority. A name found in linkDir or an earlier directory wins.
var vendorLinkDirs = []string{"/run/systemd/network", "/usr/local/lib/systemd/network", "/usr/lib/systemd/network", "/lib/systemd/network"}

// sysClassNet is a variable for the same reason linkDir is.
var sysClassNet = "/sys/class/net"

// userspaceName is the kernel's name_assign_type for an interface that was
// renamed after it appeared, which is what a NamePolicy does.
const userspaceName = "4"

const (
	matchSection = "[Match]"
	linkSection  = "[Link]"
)

// readLinkFile returns the settings of one section, the main file's first and
// then those of its drop-ins, which is the order systemd applies them in.
func readLinkFile(file, section string) ([]string, error) {
	contents, err := os.ReadFile(file) //nolint:gosec // a .link file systemd itself reads for this machine
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	settings := parseLinkSection(contents, section)
	dropIns, err := systemdFiles(filepath.Base(file)+".d", ".conf")
	if err != nil {
		return nil, err
	}
	for _, dropIn := range dropIns {
		contents, err := os.ReadFile(dropIn) //nolint:gosec // a drop-in systemd itself reads for this machine
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", dropIn, err)
		}
		settings = append(settings, parseLinkSection(contents, section)...)
	}
	return settings, nil
}

// systemdFiles lists the files with a suffix in one subdirectory of every
// systemd network directory, in the order systemd reads them.
func systemdFiles(subdirectory, suffix string) ([]string, error) {
	byName := make(map[string]string)
	for _, directory := range append([]string{linkDir}, vendorLinkDirs...) {
		entries, err := os.ReadDir(filepath.Join(directory, subdirectory))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list systemd link files: %w", err)
		}
		for _, entry := range entries {
			if _, overridden := byName[entry.Name()]; overridden || !strings.HasSuffix(entry.Name(), suffix) {
				continue
			}
			byName[entry.Name()] = filepath.Join(directory, subdirectory, entry.Name())
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	slices.Sort(names)
	files := make([]string, len(names))
	for i, name := range names {
		files[i] = byName[name]
	}
	return files, nil
}

func parseLinkSection(contents []byte, section string) []string {
	var settings []string
	var inSection bool
	scanner := bufio.NewScanner(bytes.NewReader(contents))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inSection = strings.EqualFold(line, section)
			continue
		}
		if inSection && strings.Contains(line, "=") {
			settings = append(settings, line)
		}
	}
	return settings
}

// governingLinkFile finds the file systemd would apply to the NIC without
// Mesh's own. udev records only the file that governed when the NIC appeared,
// so once that was Mesh's, the one behind it has to be looked up. A match that
// can't be decided here is an error: the wrong file renames the NIC.
func governingLinkFile(mac string, properties map[string]string) (string, error) {
	files, err := systemdFiles("", ".link")
	if err != nil {
		return "", err
	}
	for _, file := range files {
		if filepath.Base(file) == linkFile {
			continue
		}
		contents, err := os.ReadFile(file) //nolint:gosec // a .link file systemd itself reads for this machine
		if err != nil {
			return "", fmt.Errorf("read %s: %w", file, err)
		}
		// An empty file, or a link to /dev/null, switches a name off.
		if len(contents) == 0 {
			continue
		}
		match, err := readLinkFile(file, matchSection)
		if err != nil {
			return "", err
		}
		switch matchLinkFile(match, mac, properties) {
		case linkMatches:
			return file, nil
		case linkUndecided:
			return "", fmt.Errorf("cannot tell whether %s names this network card; run mesh wake deny, restart this machine, then run mesh wake allow again", file)
		case linkDiffers:
		}
	}
	return "", nil
}

type linkVerdict int

const (
	linkDiffers linkVerdict = iota
	linkMatches
	linkUndecided
)

// matchLinkFile evaluates a [Match] section. One condition that fails decides
// it, whatever the others are.
func matchLinkFile(settings []string, mac string, properties map[string]string) linkVerdict {
	conditions := make(map[string][]string)
	for _, setting := range settings {
		key, value, _ := strings.Cut(setting, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if value == "" {
			delete(conditions, key)
			continue
		}
		conditions[key] = append(conditions[key], strings.Fields(value)...)
	}
	verdict := linkMatches
	for key, values := range conditions {
		switch matchLinkCondition(key, values, mac, properties) {
		case linkDiffers:
			return linkDiffers
		case linkUndecided:
			verdict = linkUndecided
		case linkMatches:
		}
	}
	return verdict
}

func matchLinkCondition(key string, values []string, mac string, properties map[string]string) linkVerdict {
	switch key {
	case "MACAddress", "PermanentMACAddress":
		return matchLinkMAC(values, mac)
	case "OriginalName":
		// This is the kernel's name for the NIC, which a renamed one no longer has.
		if slices.Contains(values, "*") {
			return linkMatches
		}
		return linkUndecided
	case "Path":
		return matchLinkGlobs(values, properties["ID_PATH"])
	case "Driver":
		return matchLinkGlobs(values, properties["ID_NET_DRIVER"])
	case "Type":
		if kind := properties["DEVTYPE"]; kind != "" {
			return matchLinkGlobs(values, kind)
		}
		return matchLinkGlobs(values, "ether")
	case "Kind":
		// Only virtual interfaces have a kind.
		virtual := strings.HasPrefix(properties["DEVPATH"], "/devices/virtual/")
		if virtual || properties["DEVPATH"] == "" || strings.HasPrefix(values[0], "!") {
			return linkUndecided
		}
		return linkDiffers
	default:
		return linkUndecided
	}
}

func matchLinkMAC(values []string, mac string) linkVerdict {
	for _, value := range values {
		address, err := net.ParseMAC(value)
		if err == nil && strings.EqualFold(address.String(), mac) {
			return linkMatches
		}
	}
	return linkDiffers
}

func matchLinkGlobs(patterns []string, value string) linkVerdict {
	if value == "" {
		return linkUndecided
	}
	for _, pattern := range patterns {
		if strings.ContainsAny(pattern, `!"'\`) {
			return linkUndecided
		}
		matched, err := path.Match(pattern, value)
		if err != nil {
			return linkUndecided
		}
		if matched {
			return linkMatches
		}
	}
	return linkDiffers
}
