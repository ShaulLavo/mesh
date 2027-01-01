package cli

import (
	"bytes"
	"slices"
	"time"
	"unicode"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

const (
	// keySequenceWait is how long the first byte of an unfinished key sequence
	// waits for the rest. A terminal writes a sequence at once, so only an Escape
	// or alt+[ pressed by hand takes this long, and nobody notices it.
	keySequenceWait = 10 * time.Millisecond
	// abandonedPasteWait is how long a paste must be silent before the detach key
	// alone ends it. A client that replaced the one sending the paste never sends
	// the rest, and without this the key would stay part of the paste for ever.
	abandonedPasteWait = 2 * time.Second
	// maxKeySequence is longer than any key sequence a terminal sends.
	maxKeySequence = 64
)

// inputScanner finds the keys that belong to this client in terminal input. A
// program can change how the terminal sends them: ctrl+] is one byte, or
// ESC[93;5u in the kitty keyboard mode, or ESC[27;5;93~ with modifyOtherKeys.
// It never changes the input, it only decides where to cut it.
type inputScanner struct {
	decoder uv.EventDecoder
	pasting bool
	// pastedAt is when the paste last brought anything but the detach key.
	pastedAt time.Time
	// loneKey is the start of a key that came alone during a paste. It was already
	// forwarded; the rest completes it only within keySequenceWait of loneKeyAt.
	loneKey   []byte
	loneKeyAt time.Time
	// tail is the end of the last input when a sequence may continue in the next.
	// During a paste it was already forwarded; otherwise it is held back.
	tail []byte
	// heldKey ends a claimed key that came alone after a silent paste. It detaches
	// unless more input follows within keySequenceWait.
	heldKey []byte
	// heldAt is when the first byte of a held tail or the held key arrived.
	heldAt time.Time
}

// scan returns the bytes for the session and whether a claimed key follows them.
func (s *inputScanner) scan(claimed, input []byte) ([]byte, bool) {
	if len(s.heldKey) > 0 && s.keyStillDown(claimed, input) {
		s.heldKey = append(s.heldKey, input...)
		return nil, false
	}
	// Other input after a held key shows that the paste still goes on.
	resumed := len(s.heldKey) > 0
	if resumed {
		input = slices.Concat(s.heldKey, input)
		s.heldKey = nil
	}
	alone := s.pasting && !resumed && s.arrivedAlone(claimed, input)
	if alone && len(s.loneKey) == 0 && time.Since(s.pastedAt) >= abandonedPasteWait {
		s.heldKey, s.heldAt = slices.Clone(input), time.Now()
		return nil, false
	}
	payload, taken := s.cut(claimed, input)
	if s.pasting && !alone {
		s.pastedAt = time.Now()
	}
	return payload, taken
}

// arrivedAlone reports whether a paste brought one claimed key and nothing else, or
// the start of a key, which it keeps because a read can end inside a sequence.
func (s *inputScanner) arrivedAlone(claimed, input []byte) bool {
	start := s.loneKey
	s.loneKey = nil
	if len(start) > 0 && time.Since(s.loneKeyAt) >= keySequenceWait {
		// The rest never came, so it was pasted text.
		s.pastedAt = s.loneKeyAt
		start = nil
	}
	key := slices.Concat(start, input)
	if s.isClaimedKey(claimed, key) {
		return true
	}
	if len(key) == 0 || !unfinishedKey(key) {
		return false
	}
	if len(start) == 0 {
		s.loneKeyAt = time.Now()
	}
	s.loneKey = key
	return true
}

// isClaimedKey reports whether the input is one claimed key and nothing else.
func (s *inputScanner) isClaimedKey(claimed, input []byte) bool {
	if len(input) == 0 {
		return false
	}
	length, taken := s.next(claimed, input)
	return taken && length == len(input)
}

// keyStillDown reports whether the input only repeats or releases a claimed key.
func (s *inputScanner) keyStillDown(claimed, input []byte) bool {
	for len(input) > 0 {
		length, event := s.decoder.Decode(input)
		var held uv.Key
		switch event := event.(type) {
		case uv.KeyReleaseEvent:
			held = uv.Key(event)
		case uv.KeyPressEvent:
			held = uv.Key(event)
		}
		key, ok := controlByte(held)
		if !ok || !slices.Contains(claimed, key) || s.isClaimedKey(claimed, input[:length]) {
			return false
		}
		input = input[length:]
	}
	return true
}

// cut finds where a claimed key begins, or where input may continue later.
func (s *inputScanner) cut(claimed, input []byte) ([]byte, bool) {
	waiting := s.holding()
	buf := slices.Concat(s.tail, input)
	forwarded := 0
	if s.pasting {
		forwarded = len(s.tail)
	}
	s.tail = nil
	for at := 0; at < len(buf); {
		if s.pasting {
			at = s.skipPaste(buf, at)
			continue
		}
		if unfinishedKey(buf[at:]) && !claimsEscape(claimed, buf[at:]) {
			s.tail = buf[at:]
			if !waiting || at > 0 {
				s.heldAt = time.Now()
			}
			return buf[forwarded:at], false
		}
		length, taken := s.next(claimed, buf[at:])
		if taken {
			return buf[forwarded:at], true
		}
		at += length
	}
	return buf[forwarded:], false
}

// next measures the key or byte at the start of buf and reports whether it is claimed.
func (s *inputScanner) next(claimed, buf []byte) (int, bool) {
	if !bytes.HasPrefix(buf, []byte("\x1b[")) {
		return 1, slices.Contains(claimed, buf[0])
	}
	length, event := s.decoder.Decode(buf)
	switch event := event.(type) {
	case uv.PasteStartEvent:
		s.pasting = true
	case uv.KeyPressEvent:
		// A key held down may have been pressed for a client that is gone by now.
		key, ok := controlByte(uv.Key(event))
		return length, ok && !event.IsRepeat && slices.Contains(claimed, key)
	}
	return length, false
}

func (s *inputScanner) skipPaste(buf []byte, at int) int {
	if end := bytes.Index(buf[at:], []byte(ansi.BracketedPasteEnd)); end >= 0 {
		s.pasting = false
		return at + end + len(ansi.BracketedPasteEnd)
	}
	s.tail = buf[max(at, len(buf)-len(ansi.BracketedPasteEnd)+1):]
	return len(buf)
}

// holding reports whether input waits for what may follow it.
func (s *inputScanner) holding() bool {
	return len(s.heldKey) > 0 || !s.pasting && len(s.tail) > 0
}

// takeKey reports whether a held key waited, and drops it: the client detaches.
func (s *inputScanner) takeKey() bool {
	held := len(s.heldKey) > 0
	s.heldKey = nil
	return held
}

// release gives up waiting for the rest of a sequence and returns its start.
func (s *inputScanner) release() []byte {
	if s.pasting {
		return nil
	}
	held := s.tail
	s.tail = nil
	return held
}

// unfinishedKey reports whether more input could still complete the sequence.
func unfinishedKey(buf []byte) bool {
	if buf[0] != ansi.ESC || len(buf) >= maxKeySequence {
		return false
	}
	if len(buf) == 1 {
		return true
	}
	return buf[1] == '[' && !slices.ContainsFunc(buf[2:], func(b byte) bool { return b < ' ' || b > '?' })
}

// claimsEscape keeps --detach-key ctrl+[ immediate: Escape is the whole key.
func claimsEscape(claimed, buf []byte) bool {
	return len(buf) == 1 && slices.Contains(claimed, ansi.ESC)
}

// controlByte is the byte a terminal sends for the key while no program has
// changed its keyboard mode, following the table in the kitty keyboard protocol.
// Keys are configured and compared as that byte, so the same keys work in every mode.
func controlByte(key uv.Key) (byte, bool) {
	mod := key.Mod &^ (uv.ModCapsLock | uv.ModNumLock | uv.ModScrollLock)
	code := key.Code
	if code > unicode.MaxASCII && key.BaseCode != 0 {
		code = key.BaseCode // the same key on a layout with another alphabet
	}
	if mod == uv.ModCtrl {
		return plainControlByte(unicode.ToLower(code))
	}
	if mod != uv.ModCtrl|uv.ModShift {
		return 0, false
	}
	// The decoder overwrites ShiftedCode when it also gets a BaseCode.
	if key.ShiftedCode != 0 && key.BaseCode == 0 {
		code = key.ShiftedCode
	}
	return shiftedControlByte(code)
}

func plainControlByte(code rune) (byte, bool) {
	switch code {
	case '/':
		return ansi.US, true
	case '8', '?':
		return ansi.DEL, true
	case '3', '4', '5', '6', '7':
		code += '[' - '3' // the digits stand for [ \ ] ^ _
	}
	if code >= 'a' && code <= 'z' || code >= '[' && code <= '_' {
		return byte(code & ansi.US), true
	}
	return 0, false
}

// shiftedControlByte leaves out letters: ctrl+shift+a is a key of its own. A
// terminal may report only the unshifted key; those are read as on a US keyboard.
func shiftedControlByte(code rune) (byte, bool) {
	switch code {
	case '6', '^':
		return ansi.RS, true
	case '-', '_':
		return ansi.US, true
	case '/', '?':
		return ansi.DEL, true
	}
	return 0, false
}
