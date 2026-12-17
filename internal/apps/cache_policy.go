package apps

import (
	"mime"
	"net/http"
	"regexp"
	"strings"
)

const (
	cacheControlHeader = "Cache-Control"
	cacheNoStore       = "no-store"
	cachePrivate       = "private"
	cachePublic        = "public"
	cacheSharedMaxAge  = "s-maxage"
)

// A quoted directive argument may contain commas, as in private="a, b".
var cacheDirective = regexp.MustCompile(`(?:[^,"]|"(?:[^"\\]|\\.)*")+`)

// setPrivateCachePolicy lets the viewer's browser keep what the app marks
// cacheable while keeping app data out of shared caches. Everything else is
// no-store, so opening an HTML page always passes the view check again.
func setPrivateCachePolicy(response *http.Response) {
	// A 304 without a policy keeps the one stored with the 200, which came from
	// here. Adding no-store would make the browser drop the copy it just checked.
	if response.StatusCode == http.StatusNotModified && len(response.Header.Values(cacheControlHeader)) == 0 {
		return
	}
	policy := cacheNoStore
	if cacheableAppResponse(response) {
		policy = privateCachePolicy(response.Header.Values(cacheControlHeader))
	}
	response.Header.Set(cacheControlHeader, policy)
}

func cacheableAppResponse(response *http.Response) bool {
	// A 304 refreshes the stored policy of a response the browser already holds.
	// It usually has no Content-Type, and HTML is never stored.
	if response.StatusCode == http.StatusNotModified {
		return true
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return false
	}
	// net/http sniffs a missing type after this point, so it may become HTML.
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	switch mediaType {
	case "", "text/html", "application/xhtml+xml":
		return false
	default:
		return true
	}
}

func privateCachePolicy(upstream []string) string {
	kept := []string{cachePrivate}
	stated := false
	for _, directive := range cacheDirective.FindAllString(strings.Join(upstream, ","), -1) {
		directive = strings.TrimSpace(directive)
		if directive == "" {
			continue
		}
		stated = true
		name, _, _ := strings.Cut(directive, "=")
		switch strings.ToLower(strings.TrimSpace(name)) {
		case cacheNoStore:
			return cacheNoStore
		case cachePublic, cachePrivate, cacheSharedMaxAge:
			// private="field" would let shared caches store the rest, so the
			// bare form replaces it along with the shared-cache directives.
		default:
			kept = append(kept, directive)
		}
	}
	if !stated {
		return cacheNoStore
	}
	return strings.Join(kept, ", ")
}
