// Package usage collects bounded subscription quota observations for the Mesh daemon.
package usage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shaul/mesh/internal/protocol"
)

const (
	providerCodex   = "codex"
	statusNoData    = "no-data"
	statusReady     = "ready"
	statusUnknown   = "unknown"
	statusWarning   = "warning"
	statusAllowed   = "allowed"
	statusExhausted = "exhausted"
	statusDisabled  = "disabled"
	scopeSpark      = "spark"
	labelSpark      = "Spark"
	scopeCodeReview = "code-review"
)

const (
	maxProviderFile = 2 << 20
	maxProviderBody = 1 << 20
	maxEpochSecond  = 253402300799
	providerTimeout = 5 * time.Second
)

var (
	errProviderState    = errors.New("provider state unavailable")
	errProviderPayload  = errors.New("invalid provider quota response")
	errProviderRequest  = errors.New("provider quota request failed")
	errProviderIdentity = errors.New("provider account changed")
)

func providerFile(ctx context.Context, path string, private bool, maximum int64) ([]byte, os.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("read provider state: %w", err)
	}
	// Nonblocking open keeps a FIFO or device from holding the daemon's attempt.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) // #nosec G304 -- local source path from private daemon configuration.
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, ErrNeedsLogin
	}
	if err != nil {
		return nil, nil, errProviderState
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maximum {
		return nil, nil, errProviderState
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() || private && info.Mode().Perm()&0o077 != 0 {
		return nil, nil, errProviderState
	}
	data, err := io.ReadAll(io.LimitReader(file, maximum+1))
	if err != nil || int64(len(data)) > maximum {
		return nil, nil, errProviderState
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("read provider state: %w", err)
	}
	return data, info, nil
}

func decodeProviderJSON(data []byte, dst any) error {
	input := json.NewDecoder(bytes.NewReader(data))
	if input.Decode(dst) != nil || input.Decode(new(json.RawMessage)) != io.EOF {
		return errProviderPayload
	}
	return nil
}

func newProviderHTTP(transport http.RoundTripper) *http.Client {
	if transport == nil {
		// No environment proxy or reused connection can redirect or replay a credential read.
		transport = &http.Transport{DisableKeepAlives: true}
	}
	return &http.Client{
		Transport:     transport,
		Timeout:       providerTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func readProviderJSON(client *http.Client, req *http.Request, dst any) error {
	response, err := client.Do(req)
	if err != nil {
		return errProviderRequest
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusUnauthorized {
		return ErrNeedsLogin
	}
	if response.StatusCode != http.StatusOK || response.ContentLength > maxProviderBody {
		return errProviderRequest
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxProviderBody+1))
	if err != nil || len(body) > maxProviderBody {
		return errProviderPayload
	}
	return decodeProviderJSON(body, dst)
}

func opaqueProviderID(namespace string, parts ...string) string {
	return namespace + "-" + providerFingerprint(parts...)
}

func providerFingerprint(parts ...string) string {
	hash := sha256.New()
	for _, part := range parts {
		_, _ = io.WriteString(hash, strconv.Itoa(len(part))+":"+part)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func providerNumber(value float64, maximum float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value <= maximum
}

func providerPercent(value *float64) *float64 {
	if value == nil || !providerNumber(*value, 100) {
		return nil
	}
	return value
}

func providerISOTime(value string) *time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || parsed.Year() < 1 || parsed.IsZero() {
		return nil
	}
	utc := parsed.UTC()
	if utc.Year() > 9999 || utc.Year() < 1 {
		return nil
	}
	return &utc
}

func providerEpochTime(seconds float64) *time.Time {
	if !providerNumber(seconds, maxEpochSecond) || seconds == 0 {
		return nil
	}
	whole, fraction := math.Modf(seconds)
	value := time.Unix(int64(whole), int64(math.Round(fraction*1e9))).UTC()
	return &value
}

func providerObserved(value *time.Time, now time.Time) *time.Time {
	if value == nil || value.After(now) {
		return nil
	}
	return value
}

func providerPlan(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "free", "claude_free":
		return "Free"
	case "go":
		return "Go"
	case "plus":
		return "Plus"
	case "pro", "claude_pro":
		return "Pro"
	case "promax":
		return "promax"
	case "max", "claude_max", "claude_max_5x", "claude_max_20x":
		return "Max"
	case "max_5x":
		return "Max 5x"
	case "max_20x":
		return "Max 20x"
	case "team", "claude_team":
		return "Team"
	case "business":
		return "Business"
	case "enterprise", "claude_enterprise":
		return "Enterprise"
	case "edu":
		return "Edu"
	default:
		return "Unknown"
	}
}

func providerWindowStatus(percent *float64, covered *bool) string {
	if percent == nil {
		return statusUnknown
	}
	if *percent < 100 {
		return statusAllowed
	}
	if covered != nil && *covered {
		return statusWarning
	}
	return statusExhausted
}

func codexWindowLabel(minutes *float64) (string, string) {
	if minutes == nil {
		return "", "Quota"
	}
	switch *minutes {
	case 300:
		return "five_hour", "5-hour"
	case 10080:
		return "weekly", "Weekly"
	case 43200:
		return "monthly", "Monthly"
	default:
		return "", strconv.FormatFloat(*minutes, 'f', -1, 64) + " min"
	}
}

func appendCodexWindow(windows []protocol.UsageWindow, window protocol.UsageWindow, position string) []protocol.UsageWindow {
	id, label := codexWindowLabel(window.WindowMinutes)
	if id == "" {
		id = position
	}
	if window.Scope != "" {
		id = window.Scope + ":" + id
	}
	for _, existing := range windows {
		if existing.ID == id {
			id += ":" + position
			break
		}
	}
	window.ID = id
	if window.Label == "" {
		window.Label = label
	}
	return append(windows, window)
}
