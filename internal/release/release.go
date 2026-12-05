// Package release identifies Mesh builds and packaged binaries.
package release

import (
	"crypto/sha256"
	"fmt"
	"runtime"
	"strconv"
	"strings"
)

const (
	CurrentStateVersion   = 19
	CurrentWorkerProtocol = 1
	CurrentUpdateProtocol = 1
)

// Platform identifies one release build target.
type Platform struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
}

func (p Platform) String() string { return p.OS + "/" + p.Arch }

// CurrentPlatform identifies the process build target.
func CurrentPlatform() Platform { return Platform{OS: runtime.GOOS, Arch: runtime.GOARCH} }

// Build describes the executable that is running, rather than a file which may
// have replaced it on disk since process start.
type Build struct {
	Version        string   `json:"version"`
	Commit         string   `json:"commit"`
	Digest         string   `json:"digest"`
	Platform       Platform `json:"platform"`
	Modified       bool     `json:"modified"`
	StateVersion   int      `json:"stateVersion"`
	WorkerProtocol int      `json:"workerProtocol"`
	UpdateProtocol int      `json:"updateProtocol"`
	// UpdateKey is the fingerprint of the embedded release key.
	UpdateKey string `json:"updateKey,omitempty"`
}

// CompareVersions compares two stable Mesh release tags.
func CompareVersions(a, b string) (int, error) {
	left, err := parseComparableVersion(a)
	if err != nil {
		return 0, err
	}
	right, err := parseComparableVersion(b)
	if err != nil {
		return 0, err
	}
	for index := range left {
		if left[index] < right[index] {
			return -1, nil
		}
		if left[index] > right[index] {
			return 1, nil
		}
	}
	return 0, nil
}

func parseComparableVersion(value string) ([3]uint64, error) {
	stable, metadata, hasMetadata := strings.Cut(value, "+")
	if !hasMetadata {
		return parseVersion(stable)
	}
	if !validBuildMetadata(metadata) || strings.Contains(metadata, "+") {
		return [3]uint64{}, fmt.Errorf("release: version %q has invalid build metadata", value)
	}
	return parseVersion(stable)
}

func validBuildMetadata(value string) bool {
	if value == "" {
		return false
	}
	for _, identifier := range strings.Split(value, ".") {
		if identifier == "" {
			return false
		}
		for _, character := range identifier {
			if character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || character == '-' {
				continue
			}
			return false
		}
	}
	return true
}

func validDigest(value string) bool {
	return len(value) == sha256.Size*2 && validLowerHex(value)
}

func validLowerHex(value string) bool {
	for _, character := range value {
		if character >= '0' && character <= '9' || character >= 'a' && character <= 'f' {
			continue
		}
		return false
	}
	return true
}

func parseVersion(value string) ([3]uint64, error) {
	var parsed [3]uint64
	if !strings.HasPrefix(value, "v") {
		return parsed, fmt.Errorf("release: version %q must be vMAJOR.MINOR.PATCH", value)
	}
	parts := strings.Split(strings.TrimPrefix(value, "v"), ".")
	if len(parts) != len(parsed) {
		return parsed, fmt.Errorf("release: version %q must be vMAJOR.MINOR.PATCH", value)
	}
	for index, part := range parts {
		if part == "" || len(part) > 1 && part[0] == '0' {
			return parsed, fmt.Errorf("release: version %q is not canonical", value)
		}
		number, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return parsed, fmt.Errorf("release: version %q is invalid: %w", value, err)
		}
		parsed[index] = number
	}
	return parsed, nil
}
