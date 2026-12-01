package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

type dashboardFeedValue struct {
	Present bool   `json:"present"`
	URL     string `json:"url"`
}

func (v dashboardFeedValue) Digest() string {
	data, _ := json.Marshal(v)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validatedFeedConfig(contents []byte, path string) (dashboardFeedValue, error) {
	if err := checkConfigJSON(json.NewDecoder(bytes.NewReader(contents)), 0); err != nil {
		return dashboardFeedValue{}, err
	}
	config, err := parseHostConfig(contents, path)
	if err != nil {
		return dashboardFeedValue{}, err
	}
	if config.Dashboard != nil && config.Dashboard.Theme != "" {
		if err := ValidateDashboardTheme(config.Dashboard.Theme); err != nil {
			return dashboardFeedValue{}, err
		}
	}
	fields, err := configurationFields(contents)
	if err != nil {
		return dashboardFeedValue{}, err
	}
	dashboard, ok := fields["dashboard"]
	if !ok || bytes.Equal(bytes.TrimSpace(contents[dashboard.start:dashboard.end]), []byte("null")) {
		return dashboardFeedValue{}, nil
	}
	nested, err := configurationFields(contents[dashboard.start:dashboard.end])
	if err != nil {
		return dashboardFeedValue{}, err
	}
	_, present := nested["usageFeedURL"]
	value := dashboardFeedValue{Present: present}
	if config.Dashboard != nil {
		value.URL = config.Dashboard.UsageFeedURL
	}
	return value, nil
}

type configurationSpan struct{ start, end int }

func configurationFields(contents []byte) (map[string]configurationSpan, error) {
	decoder := json.NewDecoder(bytes.NewReader(contents))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, errors.New("configuration: JSON object required")
	}
	result := make(map[string]configurationSpan)
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("configuration field: %w", err)
		}
		start := int(decoder.InputOffset())
		for start < len(contents) && (contents[start] == ':' || bytes.ContainsRune([]byte(" \t\r\n"), rune(contents[start]))) {
			start++
		}
		var raw json.RawMessage
		if err = decoder.Decode(&raw); err != nil {
			return nil, fmt.Errorf("configuration value: %w", err)
		}
		result[key.(string)] = configurationSpan{start, int(decoder.InputOffset())}
	}
	if _, err = decoder.Token(); err != nil {
		return nil, fmt.Errorf("configuration object: %w", err)
	}
	return result, nil
}
func replaceFeedValue(contents []byte, value dashboardFeedValue) ([]byte, error) {
	if !value.Present {
		return nil, errors.New("configuration delivery requires an explicit feed value")
	}
	fields, err := configurationFields(contents)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(value.URL)
	if err != nil {
		return nil, fmt.Errorf("encode usage feed: %w", err)
	}
	dashboard, exists := fields["dashboard"]
	if !exists {
		return insertConfigurationField(contents, fields, "dashboard", append(append([]byte(`{"usageFeedURL":`), encoded...), '}')), nil
	}
	raw := contents[dashboard.start:dashboard.end]
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return spliceConfiguration(contents, dashboard, append(append([]byte(`{"usageFeedURL":`), encoded...), '}')), nil
	}
	nested, err := configurationFields(raw)
	if err != nil {
		return nil, err
	}
	if span, found := nested["usageFeedURL"]; found {
		return spliceConfiguration(contents, configurationSpan{dashboard.start + span.start, dashboard.start + span.end}, encoded), nil
	}
	return spliceConfiguration(contents, dashboard, insertConfigurationField(raw, nested, "usageFeedURL", encoded)), nil
}
func insertConfigurationField(contents []byte, fields map[string]configurationSpan, key string, value []byte) []byte {
	end := len(bytes.TrimRight(contents, " \t\r\n")) - 1
	field := []byte(`"` + key + `":`)
	if len(fields) != 0 {
		field = append([]byte{','}, field...)
	}
	field = append(field, value...)
	return spliceConfiguration(contents, configurationSpan{end, end}, field)
}
func spliceConfiguration(contents []byte, span configurationSpan, value []byte) []byte {
	result := make([]byte, 0, len(contents)-span.end+span.start+len(value))
	result = append(result, contents[:span.start]...)
	result = append(result, value...)
	return append(result, contents[span.end:]...)
}

func preserveExplicitFeedDisable(dir *os.File, config hostConfig, next []byte) ([]byte, error) {
	if config.Dashboard == nil || config.Dashboard.UsageFeedURL != "" {
		return next, nil
	}
	prior, err := readClientConfig(dir)
	if errors.Is(err, os.ErrNotExist) {
		return next, nil
	}
	if err != nil {
		return nil, err
	}
	fields, err := configurationFields(prior)
	if err != nil {
		return nil, err
	}
	dashboard, ok := fields["dashboard"]
	if !ok || bytes.Equal(bytes.TrimSpace(prior[dashboard.start:dashboard.end]), []byte("null")) {
		return next, nil
	}
	nested, err := configurationFields(prior[dashboard.start:dashboard.end])
	if err != nil {
		return nil, err
	}
	feed, present := nested["usageFeedURL"]
	if !present || !bytes.Equal(bytes.TrimSpace(prior[dashboard.start+feed.start:dashboard.start+feed.end]), []byte(`""`)) {
		return next, nil
	}
	return replaceFeedValue(next, dashboardFeedValue{Present: true})

}
