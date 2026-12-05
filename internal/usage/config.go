package usage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

type config struct {
	AntigravityCLI string `json:"antigravityCLI"`
	ClaudeCache    string `json:"claudeCache"`
	CodexAuth      string `json:"codexAuth"`
}

// Open loads local configuration. Provider work starts only on demand.
func Open(ctx context.Context, configDir, stateDir, hostID, bootID string) (*Store, error) {
	sources, err := loadSources(configDir)
	if err != nil {
		return nil, err
	}
	file := ""
	if len(sources) != 0 {
		file = filepath.Join(stateDir, "usage-cache.json")
	}
	store := newStore(ctx, hostID, file, sources, time.Now)
	store.bootID = bootID
	return store, nil
}

func loadSources(dir string) ([]Source, error) {
	if dir == "" {
		return nil, nil
	}
	data, err := readPrivateFile(filepath.Join(dir, "usage.json"), 64<<10)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("could not read private usage.json")
	}
	var settings config
	if decodeExact(data, &settings) != nil || !validConfig(settings) {
		return nil, errors.New("usage.json needs absolute provider source paths and a Linux daemon for Antigravity")
	}
	return sourcesFor(settings), nil
}

func validConfig(settings config) bool {
	return optionalAbsolute(settings.ClaudeCache) && optionalAbsolute(settings.CodexAuth) &&
		(settings.AntigravityCLI == "" || runtime.GOOS == "linux" && filepath.IsAbs(settings.AntigravityCLI))
}

func optionalAbsolute(path string) bool { return path == "" || filepath.IsAbs(path) }

func sourcesFor(settings config) []Source {
	sources := make([]Source, 0, 3)
	if settings.ClaudeCache != "" {
		sources = append(sources, NewClaudeSource(settings.ClaudeCache))
	}
	if settings.CodexAuth != "" {
		sources = append(sources, NewCodexSource(settings.CodexAuth))
	}
	if path := settings.AntigravityCLI; path != "" {
		sources = append(sources, Source{
			ID: SourceAntigravity, Provider: "antigravity",
			Identity: func(context.Context) (string, error) { return SourceAntigravity, nil },
			GuardedRead: func(ctx context.Context, record func(launchIdentity) error) ([]protocol.UsageAccount, error) {
				return readAntigravity(ctx, path, record)
			},
		})
	}
	return sources
}
