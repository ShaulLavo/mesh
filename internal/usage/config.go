package usage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

type config struct {
	ClaudeCache string       `json:"claudeCache"`
	CodexAuth   string       `json:"codexAuth"`
	CodexProxy  *proxyConfig `json:"codexProxy"`
}

type proxyConfig struct {
	Origin  string `json:"origin"`
	KeyFile string `json:"keyFile"`
}

// Open loads local configuration. Provider work starts only on demand.
func Open(ctx context.Context, configDir, stateDir, hostID string) (*Store, error) {
	sources, err := loadSources(configDir)
	if err != nil {
		return nil, err
	}
	file := ""
	if len(sources) != 0 {
		file = filepath.Join(stateDir, "usage-cache.json")
	}
	return newStore(ctx, hostID, file, sources, time.Now), nil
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
		return nil, errors.New("usage.json needs absolute source paths and a loopback-only Codex proxy origin")
	}
	return sourcesFor(settings), nil
}

func validConfig(settings config) bool {
	if !optionalAbsolute(settings.ClaudeCache) || !optionalAbsolute(settings.CodexAuth) {
		return false
	}
	proxy := settings.CodexProxy
	return proxy == nil || filepath.IsAbs(proxy.KeyFile) && proxyUsageURL(proxy.Origin) != ""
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
	if proxy := settings.CodexProxy; proxy != nil {
		sources = append(sources, NewCodexProxySource(proxy.Origin, proxy.KeyFile))
	}
	return sources
}
