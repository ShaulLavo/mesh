package privacy

import (
	"regexp"
	"strings"
	"testing"
)

var addressAlias = regexp.MustCompile(`ip-[0-9a-f]{6}`)

func TestAddressesAreHiddenAfterEverySeparator(t *testing.T) {
	m := New()
	separators := []struct {
		text string
		// A label made of hex digits can be a group of the address, so it may be hidden too.
		hexLabel bool
	}{
		{text: ""},
		{text: "dial "},
		{text: "_"},
		{text: "peer_"},
		{text: "-"},
		{text: "="},
		{text: `"`},
		{text: `'`},
		{text: "("},
		{text: "["},
		{text: "{"},
		{text: "<"},
		{text: ","},
		{text: "\x1b[31m"},
		{text: "\x1b[0m"},
		{text: "addr:"},
		{text: "id:"},
		{text: "db:", hexLabel: true},
		{text: "cafe:", hexLabel: true},
		{text: "add:", hexLabel: true},
		{text: "bad:cafe:", hexLabel: true},
	}
	addresses := []struct{ text, visible string }{
		{"2001:db8:1:2:3:4:5:6", ""},
		{"2001:DB8:1:2:3:4:5:6", ""},
		{"2001:db8::7", ""},
		{"2001:db8:1:2:3:4::5", ""},
		{"::1", ""},
		{"fd7a:115c::", ""},
		{"::ffff:192.0.2.1", ""},
		{"0:0:0:0:0:ffff:192.0.2.1", ""},
		{"fe80::1%eth0", ""},
		{"fe80:0:0:0:1:2:3:4%en0", ""},
		{"[2001:db8::7]:443", ":443"},
		{"[fe80::1%eth0]:443", ":443"},
		{"192.0.2.1", ""},
		{"192.0.2.1:443", ":443"},
	}
	endings := []string{"", " refused", ": refused", ".", ", retry", ")", `"`, "\x1b[0m", "/64"}
	read := map[string]func(string) string{
		"Text":  m.Text,
		"title": func(text string) string { return m.Value("title", text) },
		"path":  func(text string) string { return m.Value("path", text) },
	}
	for _, separator := range separators {
		for _, address := range addresses {
			for _, ending := range endings {
				input := separator.text + address.text + ending
				want := separator.text + "ip" + address.visible + ending
				short := "ip" + address.visible + ending
				for name, mask := range read {
					got := addressAlias.ReplaceAllString(mask(input), "ip")
					if got != want && (!separator.hexLabel || got != short) {
						t.Errorf("%s(%q) = %q, want %q", name, input, got, want)
					}
				}
			}
		}
	}
}

func TestAddressKeepsItsAlias(t *testing.T) {
	m := New()
	for _, tt := range []struct{ input, address string }{
		{"/work/peer_2001:db8:1:2:3:4:5:6", "2001:db8:1:2:3:4:5:6"},
		{"\x1b[31m2001:db8:1:2:3:4:5:6", "2001:db8:1:2:3:4:5:6"},
		{"db:2001:db8:1:2:3:4::5", "2001:db8:1:2:3:4::5"},
		{"db:2001:db8:1:2:3:4:5:6", "2001:db8:1:2:3:4:5:6"},
		{"id:fe80::1%eth0.", "fe80::1%eth0"},
	} {
		for name, got := range map[string]string{"Text": m.Text(tt.input), "path": m.Value("path", tt.input)} {
			if want := m.Value("ip", tt.address); !strings.Contains(got, want) {
				t.Errorf("%s(%q) = %q, want it to contain %q", name, tt.input, got, want)
			}
		}
	}
}

func TestUndecidedAddressIsHiddenWhole(t *testing.T) {
	m := New()
	for _, input := range []string{
		"2001:db8:1:2:3:4:5:6:443",
		"2001:db8:1:2:3:4:5:6:7:8:9",
		"2001:db8::1:12345",
		"2001:db8::1::2",
		"::ffff:192.0.2.1:443",
		"peerfdab:1:2:3:4:5:6:7",
		"peer2001:db8::1",
		"12:30%202001:db8::1",
	} {
		got := addressAlias.ReplaceAllString(m.Text(input), "")
		for _, group := range []string{"2001", "db8", "fdab", ":", ".", "443"} {
			if group == ":" && strings.HasPrefix(input, "12:30") {
				continue
			}
			if strings.Contains(got, group) {
				t.Errorf("Text(%q) leaves %q of the address in %q", input, group, got)
			}
		}
	}
}

func TestTextThatOnlyLooksLikeAnAddressStays(t *testing.T) {
	m := New()
	for _, text := range []string{
		"12:30", "12:30:45", "at:12:30:45", "2026-12-30T12:30:45.123Z", "1:02:03", "aa:bb:cc:dd:ee:ff",
		"v1.2.3", "1.27.5", "go1.27.5", "commit 09ae9af1", "commit:c829ee43", "sha256:0d18a898ce377e9a",
		"db:cafe", "a.b.c", "listen on ::", "10.5%", "...", ":", "1:2:3:4:5:6:7",
	} {
		if got := m.Text(text); got != text {
			t.Errorf("Text(%q) = %q", text, got)
		}
		if got := m.Value("path", text); got != text {
			t.Errorf("Value(path, %q) = %q", text, got)
		}
	}
}

// A search that starts again at every group would not end within the test timeout.
func TestVeryLongRunsAreRead(t *testing.T) {
	m := New()
	const repeats = 1 << 14
	for _, tt := range []struct {
		part   string
		hidden bool
	}{{"a:", true}, {"abcde:", false}, {"1.", true}, {"::", false}, {"a", false}} {
		text := strings.Repeat(tt.part, repeats)
		if got := m.Text(text); (got != text) != tt.hidden {
			t.Errorf("a run of %q: hidden = %v, want %v", tt.part, got != text, tt.hidden)
		}
	}
}

func BenchmarkText(b *testing.B) {
	const size = 1 << 16
	for name, text := range map[string]string{
		"line": "2026-12-30 12:30:45 session 7K3D on alice@machine at /home/alice/project build v1.2.3 commit 09ae9af1 " +
			"dial 2001:db8::1: refused, retry 192.0.2.1:443 id:550e8400-e29b-41d4-a716-446655440000 https://private.example/x",
		"words":   "connection failed, the next retry of this session is in a minute",
		"colons":  strings.Repeat("a:", size/2),
		"invalid": strings.Repeat("abcde:", size/6),
		"dots":    strings.Repeat("1.", size/2),
	} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			for b.Loop() {
				New().Text(text)
			}
		})
	}
}
