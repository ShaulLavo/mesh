package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/shaul/mesh/internal/access"
	"golang.org/x/sys/unix"
)

const profileAdministratorLimit = 256
const profilePolicyLimit = 2 << 20

type profileAdministratorPolicy struct {
	Version int      `json:"version"`
	Keys    []string `json:"keys"`
}

// ProfileAdministrator checks the enrollment used to sign fleet notes.
func ProfileAdministrator(stateDir, local, id string) bool {
	if id == local {
		return true
	}
	member, err := ProfileAdministratorMembership(stateDir, id)
	return err == nil && member
}

func TrustProfileAdministrator(ctx context.Context, stateDir, id string) error {
	if _, err := IdentityKey(id); err != nil {
		return err
	}
	err := access.WithClassWriter(ctx, stateDir, access.ClassWriterBudget, func(context.Context) error {
		registered, err := access.Registered(stateDir, access.Subject(id))
		if err != nil {
			return fmt.Errorf("inspect scoped registration: %w", err)
		}
		if registered {
			return errors.New("a scoped identity cannot become a fleet profile administrator")
		}
		return trustProfileAdministrator(stateDir, id)
	})
	if err != nil {
		return fmt.Errorf("enroll fleet profile administrator: %w", err)
	}
	return nil
}

func trustProfileAdministrator(stateDir, id string) error {
	directory := filepath.Join(stateDir, "updates")
	if err := os.MkdirAll(directory, 0700); err != nil {
		return fmt.Errorf("create profile enrollment directory: %w", err)
	}
	policy, err := readAdministratorPolicy(stateDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, key := range policy.Keys {
		if key == id {
			return nil
		}
	}
	if len(policy.Keys) >= profileAdministratorLimit {
		return errors.New("fleet profile enrollment is full")
	}
	policy.Version = 1
	policy.Keys = append(policy.Keys, id)
	raw, err := json.Marshal(policy)
	if err != nil {
		return fmt.Errorf("encode profile administrators: %w", err)
	}
	return publishGrants(directory, filepath.Join(directory, "administrators.json"), append(raw, '\n'))
}

func ProfileAdministratorMembership(stateDir, id string) (bool, error) {
	if _, err := IdentityKey(id); err != nil {
		return false, err
	}
	policy, err := readAdministratorPolicy(stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := validateAdministratorPolicy(policy); err != nil {
		return false, err
	}
	for _, key := range policy.Keys {
		if key == id {
			return true, nil
		}
	}
	return false, nil
}
func validateAdministratorPolicy(policy profileAdministratorPolicy) error {
	if policy.Version != 1 || len(policy.Keys) > profileAdministratorLimit || policy.Keys == nil {
		return errors.New("identity: invalid administrator policy")
	}
	seen := make(map[string]bool, len(policy.Keys))
	for _, key := range policy.Keys {
		if _, err := IdentityKey(key); err != nil {
			return err
		}
		if seen[key] {
			return errors.New("identity: duplicate administrator identity")
		}
		seen[key] = true
	}
	return nil
}

func administratorDirectory(stateDir string) (*os.File, error) {
	fd, err := unix.Open(filepath.Join(stateDir, "updates"), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("identity: open administrator directory: %w", err)
	}
	dir := os.NewFile(uintptr(fd), "updates")
	info, err := dir.Stat()
	if err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("identity: inspect administrator directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int64(stat.Uid) != int64(os.Geteuid()) || info.Mode().Perm()&0022 != 0 {
		_ = dir.Close()
		return nil, errors.New("identity: administrator directory must be safely owned")
	}
	return dir, nil
}
func readAdministratorPolicy(stateDir string) (profileAdministratorPolicy, error) {
	var policy profileAdministratorPolicy
	dir, err := administratorDirectory(stateDir)
	if err != nil {
		return policy, err
	}
	defer func() { _ = dir.Close() }()
	fd, err := unix.Openat(int(dir.Fd()), "administrators.json", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return policy, fmt.Errorf("identity: open administrator policy: %w", err)
	}
	file := os.NewFile(uintptr(fd), "administrators.json")
	defer func() { _ = file.Close() }()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return policy, fmt.Errorf("identity: inspect administrator policy: %w", err)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0022 != 0 || stat.Mode&0444 == 0 || stat.Nlink != 1 || int64(stat.Uid) != int64(os.Geteuid()) || stat.Size > profilePolicyLimit {
		return policy, errors.New("identity: unsafe administrator policy")
	}
	data, err := io.ReadAll(io.LimitReader(file, profilePolicyLimit+1))
	if err != nil {
		return policy, fmt.Errorf("identity: read administrator policy: %w", err)
	}
	if len(data) > profilePolicyLimit {
		return policy, errors.New("identity: administrator policy exceeds size limit")
	}
	return decodeAdministratorPolicy(data)
}
func decodeAdministratorPolicy(data []byte) (profileAdministratorPolicy, error) {
	var policy profileAdministratorPolicy
	decoder := json.NewDecoder(bytes.NewReader(data))
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') {
		return policy, errors.New("identity: administrator policy object required")
	}
	seen := make(map[string]bool)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return policy, fmt.Errorf("identity: read policy field: %w", err)
		}
		key, ok := token.(string)
		if !ok || seen[key] || key != "version" && key != "keys" {
			return policy, errors.New("identity: unknown or duplicate policy field")
		}
		seen[key] = true
		if err := decodeAdministratorField(decoder, key, &policy); err != nil {
			return policy, err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return policy, fmt.Errorf("identity: close administrator policy: %w", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return policy, errors.New("identity: trailing administrator policy data")
	}
	if err := validateAdministratorPolicy(policy); err != nil {
		return policy, err
	}
	return policy, nil
}
func decodeAdministratorField(decoder *json.Decoder, key string, policy *profileAdministratorPolicy) error {
	var target any = &policy.Version
	if key == "keys" {
		target = &policy.Keys
	}
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("identity: decode administrator field: %w", err)
	}
	return nil
}
