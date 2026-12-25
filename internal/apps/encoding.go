package apps

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
)

// Browsers list gzip first. Equal weights leave the choice to the server,
// so keep Brotli ahead of gzip regardless of the order in the request.
func acceptedCodings(accept string) []string {
	const wildcard = "*"
	weights := map[string]float64{}
	for item := range strings.SplitSeq(strings.ToLower(accept), ",") {
		name, params, weighted := strings.Cut(item, ";")
		name = strings.TrimSpace(name)
		switch name {
		case brotliCoding, gzipCoding, identityCoding, wildcard:
			weights[name] = codingWeight(params, weighted)
		}
	}
	fallback, hasWildcard := weights[wildcard]
	_, explicitIdentity := weights[identityCoding]
	offered := []string{brotliCoding, gzipCoding, identityCoding}
	for _, name := range offered {
		if _, explicit := weights[name]; !explicit {
			weights[name] = fallback
		}
	}
	// Without an explicit preference or wildcard, identity is still
	// acceptable after every positively weighted coding (RFC 9110 §12.5.3).
	usable := slices.DeleteFunc(offered, func(c string) bool { return weights[c] <= 0 })
	slices.SortStableFunc(usable, func(a, b string) int { return cmp.Compare(weights[b], weights[a]) })
	if !hasWildcard && !explicitIdentity {
		return append(usable, identityCoding)
	}
	return usable
}

func codingWeight(params string, weighted bool) float64 {
	if !weighted {
		return 1
	}
	key, value, _ := strings.Cut(params, "=")
	q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if strings.TrimSpace(key) != "q" || err != nil || !(q >= 0 && q <= 1) {
		return 0
	}
	return q
}
