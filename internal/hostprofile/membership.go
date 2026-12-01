package hostprofile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/shaul/mesh/internal/access"
)

type FleetMember struct {
	ID       string `json:"id"`
	Endpoint string `json:"endpoint"`
}

type FleetMembership struct {
	Version  int           `json:"version"`
	Name     string        `json:"name"`
	Revision uint64        `json:"revision"`
	Members  []FleetMember `json:"members"`
}

func ReadFleetMembership(path string) (FleetMembership, error) {
	var fleet FleetMembership
	f, err := os.Open(path) //nolint:gosec // path names the owner-configured local fleet membership file
	if err != nil {
		return fleet, fmt.Errorf("open fleet membership: %w", err)
	}
	defer func() { _ = f.Close() }()
	const byteLimit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(f, byteLimit+1))
	if err != nil || len(raw) > byteLimit {
		return fleet, fmt.Errorf("read fleet membership: %w", errors.Join(err, errors.New("invalid fleet membership size")))
	}
	if err := json.Unmarshal(raw, &fleet); err != nil {
		return fleet, fmt.Errorf("decode fleet membership: %w", err)
	}
	return fleet, fleet.validate()
}

func (f FleetMembership) validate() error {
	if f.Version != 1 || f.Revision == 0 || f.Name == "" || len(f.Name) > 128 || len(f.Members) == 0 || len(f.Members) > 256 {
		return errors.New("invalid fleet membership name, revision or size")
	}
	seen := make(map[string]bool, len(f.Members))
	for _, member := range f.Members {
		if seen[member.ID] {
			return errors.New("duplicate fleet member identity")
		}
		if err := member.validate(); err != nil {
			return err
		}
		seen[member.ID] = true
	}
	return nil
}

func (m FleetMember) validate() error {
	if err := access.ValidateSubject(access.Subject(m.ID)); err != nil {
		return fmt.Errorf("validate fleet member identity: %w", err)
	}
	u, err := url.Parse(m.Endpoint)
	if err != nil || u.User != nil || u.Fragment != "" {
		return errors.New("invalid fleet member endpoint")
	}
	switch u.Scheme {
	case "ws", "wss":
		if u.Host != "" {
			return nil
		}
	case "unix":
		if u.Host == "" && strings.HasPrefix(u.Path, "/") && u.RawQuery == "" {
			return nil
		}
	}
	return errors.New("fleet member requires a WebSocket or local endpoint")
}
