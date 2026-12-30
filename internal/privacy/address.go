package privacy

import (
	"net/netip"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxIPv6Length = len("ffff:ffff:ffff:ffff:ffff:ffff:255.255.255.255")

var (
	addressZone = regexp.MustCompile(`(?i)^%[a-z0-9_.-]*[a-z0-9_-]`)
	ipv4Literal = regexp.MustCompile(`(?:[0-9]{1,3}\.){3}[0-9]{1,3}`)
)

// replace masks every match of pattern, and the addresses in the text between
// the matches. No replacement is read again.
func (m *Mask) replace(pattern *regexp.Regexp, text string, mask func(string) string) string {
	var out strings.Builder
	next := 0
	for _, at := range pattern.FindAllStringIndex(text, -1) {
		out.WriteString(m.scrubAddresses(text[next:at[0]]))
		out.WriteString(mask(text[at[0]:at[1]]))
		next = at[1]
	}
	out.WriteString(m.scrubAddresses(text[next:]))
	return out.String()
}

// scrubAddresses masks IP addresses. It reads whole runs of hex digits, colons
// and dots, because where an address starts in a run such as db:2001:db8::1
// depends on what follows.
func (m *Mask) scrubAddresses(text string) string {
	var out strings.Builder
	next := 0
	for {
		start, end, found := findRun(text, next)
		if !found {
			out.WriteString(text[next:])
			return out.String()
		}
		before, _ := utf8.DecodeLastRuneInString(text[:start])
		zone := addressZone.FindString(text[end:])
		masked, zoned := m.maskRun(text[start:end], zone, unicode.IsLetter(before))
		out.WriteString(text[next:start])
		out.WriteString(masked)
		next = end
		if zoned {
			next += len(zone)
		}
	}
}

// findRun finds the next colon or dot from next on, with all hex digits, colons
// and dots around it.
func findRun(text string, next int) (start, end int, found bool) {
	at := strings.IndexAny(text[next:], ":.")
	if at < 0 {
		return 0, 0, false
	}
	start, end = next+at, next+at+1
	for start > next && isHexDigit(text[start-1]) {
		start--
	}
	for end < len(text) && (isHexDigit(text[end]) || separates(text[end])) {
		end++
	}
	return start, end, true
}

func isHexDigit(char byte) bool {
	return '0' <= char && char <= '9' || 'a' <= char && char <= 'f' || 'A' <= char && char <= 'F'
}

// maskRun reports whether zone belongs to the masked address. With inWord, the
// run begins inside a word such as id:, whose last letters can look like a group.
func (m *Mask) maskRun(run, zone string, inWord bool) (string, bool) {
	if word := leadingLetters(run); inWord && word > 0 {
		if masked, zoned, found := m.maskIPv6(run[word:], zone); found {
			return run[:word] + masked, zoned
		}
	}
	if masked, zoned, found := m.maskIPv6(run, zone); found {
		return masked, zoned
	}
	if strings.Count(run, ".") < 3 {
		return run, false
	}
	return ipv4Literal.ReplaceAllStringFunc(run, m.maskIPv4), false
}

func leadingLetters(run string) int {
	return strings.IndexFunc(run, func(r rune) bool { return !unicode.IsLetter(r) })
}

func (m *Mask) maskIPv4(literal string) string {
	if _, err := netip.ParseAddr(literal); err != nil {
		return literal
	}
	return m.alias("ip", literal)
}

// maskIPv6 hides everything between the punctuation around a run that holds an
// address. Groups that don't fit can be a label, a port or part of the address,
// so none of them is shown.
func (m *Mask) maskIPv6(run, zone string) (masked string, zoned, found bool) {
	start, end := trimPunctuation(run)
	groups := run[start:end]
	if !holdsIPv6(groups) {
		return "", false, false
	}
	zoned = end == len(run) && zone != ""
	if !zoned {
		zone = ""
	}
	return run[:start] + m.alias("ip", lastIPv6(groups)+zone) + run[end:], zoned, true
}

// trimPunctuation finds the part of run without the dots and single colons of
// the text around it. A double colon belongs to an address.
func trimPunctuation(run string) (start, end int) {
	start = len(run) - len(strings.TrimLeft(run, "."))
	if rest := run[start:]; strings.HasPrefix(rest, ":") && (!strings.HasPrefix(rest, "::") || strings.HasPrefix(rest, ":::")) {
		start++
	}
	end = start + len(strings.TrimRight(run[start:], "."))
	if rest := run[start:end]; strings.HasSuffix(rest, ":") && (!strings.HasSuffix(rest, "::") || strings.HasSuffix(rest, ":::")) {
		end--
	}
	return start, end
}

// lastIPv6 is the longest address at the end of groups, or all of groups when
// something else follows the address.
func lastIPv6(groups string) string {
	for start := max(0, len(groups)-maxIPv6Length); start < len(groups); start++ {
		if startsGroup(groups, start) && isIPv6(groups[start:]) {
			return groups[start:]
		}
	}
	return groups
}

func holdsIPv6(groups string) bool {
	if strings.Count(groups, ":") < 2 {
		return false
	}
	for start := range len(groups) {
		if startsGroup(groups, start) && startsWithIPv6(groups[start:]) {
			return true
		}
	}
	return false
}

func startsWithIPv6(groups string) bool {
	for end := 2; end <= min(len(groups), maxIPv6Length); end++ {
		if endsGroup(groups, end) && isIPv6(groups[:end]) {
			return true
		}
	}
	return false
}

func startsGroup(groups string, at int) bool {
	return at == 0 || separates(groups[at-1]) || strings.HasPrefix(groups[at:], "::")
}

func endsGroup(groups string, at int) bool {
	return at == len(groups) || separates(groups[at]) || strings.HasSuffix(groups[:at], "::")
}

func separates(char byte) bool { return char == ':' || char == '.' }

// "::" alone names no machine.
func isIPv6(text string) bool {
	address, err := netip.ParseAddr(text)
	return err == nil && address.Is6() && !address.IsUnspecified()
}
