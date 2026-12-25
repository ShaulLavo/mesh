package apps

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"

	"github.com/shaul/mesh/internal/serve"
	"golang.org/x/net/http/httpguts"
)

const (
	headersFile    = "_headers"
	maxHeadersSize = 64 << 10
	openerPolicy   = "Cross-Origin-Opener-Policy"
	embedderPolicy = "Cross-Origin-Embedder-Policy"
	resourcePolicy = "Cross-Origin-Resource-Policy"
	sameOrigin     = "same-origin"
)

type staticHeaders struct {
	source fs.FileInfo
	rules  []headerRule
}

type headerRule struct {
	pattern string
	fields  http.Header
}

func loadStaticHeaders(root string) (staticHeaders, error) {
	file, info, err := serve.LiteralRootPath(headersFile).Open(root)
	if errors.Is(err, fs.ErrNotExist) {
		return staticHeaders{}, nil
	}
	if err != nil {
		return staticHeaders{}, fmt.Errorf("app: open %s: %w", headersFile, err)
	}
	defer func() { _ = file.Close() }()
	if !info.Mode().IsRegular() || info.Size() > maxHeadersSize {
		return staticHeaders{}, fmt.Errorf("app: %s must be a regular file of at most %d bytes", headersFile, maxHeadersSize)
	}
	rules := staticHeaders{source: info}
	scanner := bufio.NewScanner(io.LimitReader(file, maxHeadersSize+1))
	scanner.Buffer(nil, maxHeadersSize+1)
	line := 0
	for scanner.Scan() {
		line++
		if err := rules.parseLine(scanner.Text()); err != nil {
			return staticHeaders{}, fmt.Errorf("app: %s line %d: %w", headersFile, line, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return staticHeaders{}, fmt.Errorf("app: read %s: %w", headersFile, err)
	}
	if rules.emptyBlock() {
		return staticHeaders{}, fmt.Errorf("app: %s line %d: missing indented header", headersFile, line)
	}
	return rules, nil
}

func (h staticHeaders) emptyBlock() bool {
	return len(h.rules) > 0 && len(h.rules[len(h.rules)-1].fields) == 0
}

func (h *staticHeaders) parseLine(raw string) error {
	line := strings.Trim(raw, " \t")
	if line == "" || strings.HasPrefix(line, "#") {
		return nil
	}
	if raw[0] == ' ' || raw[0] == '\t' {
		return h.addField(line)
	}
	if h.emptyBlock() {
		return errors.New("missing indented header before next path")
	}
	if !strings.HasPrefix(line, "/") || strings.Count(line, "*") > 1 || strings.ContainsAny(line, "?#\\:\t") || !httpguts.ValidHeaderFieldValue(line) {
		return errors.New("expected a path starting with / and at most one *")
	}
	h.rules = append(h.rules, headerRule{pattern: line, fields: make(http.Header)})
	return nil
}

func (h *staticHeaders) addField(line string) error {
	if len(h.rules) == 0 {
		return errors.New("expected a path before the first header")
	}
	key, value, _ := strings.Cut(line, ":")
	key = http.CanonicalHeaderKey(key)
	value = strings.Trim(value, " \t")
	if value == "" || !httpguts.ValidHeaderFieldValue(value) || !allowedStaticHeader(key, value) {
		return fmt.Errorf("invalid or unsupported static header %q", key)
	}
	h.rules[len(h.rules)-1].fields.Set(key, value)
	return nil
}

// Mesh owns framing, cookies, origin access and representation metadata.
func allowedStaticHeader(key, value string) bool {
	switch key {
	case openerPolicy, resourcePolicy:
		return value == sameOrigin
	case embedderPolicy:
		return value == "require-corp" || value == "credentialless"
	case cacheControlHeader:
		return true
	}
	return false
}

func (h staticHeaders) hidden(info fs.FileInfo) bool {
	return info.Name() == headersFile || h.source != nil && os.SameFile(info, h.source)
}

func (h staticHeaders) apply(header http.Header, target string) {
	for _, rule := range h.rules {
		if !rule.matches(target) {
			continue
		}
		for key, values := range rule.fields {
			header.Set(key, values[0])
		}
	}
}

func (rule headerRule) matches(target string) bool {
	prefix, suffix, splat := strings.Cut(rule.pattern, "*")
	if !splat {
		return target == prefix
	}
	rest, ok := strings.CutPrefix(target, prefix)
	return ok && strings.HasSuffix(rest, suffix)
}
