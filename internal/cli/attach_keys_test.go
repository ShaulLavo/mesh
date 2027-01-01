package cli

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/shaul/mesh/internal/protocol"
)

// These run a whole attachment. The terminal switched its keyboard mode because
// the program in the session asked for it.
func TestAttachDetachesInEveryKeyboardMode(t *testing.T) {
	nested := []protocol.SessionIdentity{{HostID: "host-b", SessionID: "BBBB"}}
	for _, test := range []struct {
		name   string
		opts   AttachOptions
		nested []protocol.SessionIdentity
		key    string
	}{
		{name: "detach kitty", key: "\x1b[93;5u"},
		{name: "detach modifyOtherKeys", key: "\x1b[27;5;93~"},
		{name: "leave all kitty", nested: nested, key: "\x1b[54;6u"},
		{name: "leave all modifyOtherKeys", nested: nested, key: "\x1b[27;6;94~"},
		{name: "explicit key kitty", opts: AttachOptions{DetachKey: 0x01, DetachKeyExplicit: true}, key: "\x1b[97;5u"},
		{name: "explicit key modifyOtherKeys", opts: AttachOptions{DetachKey: 0x01, DetachKeyExplicit: true}, key: "\x1b[27;5;97~"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := startNestingAttachment(t, test.opts)
			client.update(protocol.Control{Type: protocol.TypeAttached, NestingSupported: true, Nested: test.nested})
			client.detach([]byte(test.key)...)
		})
	}
}

func TestAttachForwardsAnotherClientsKeyUnchanged(t *testing.T) {
	client := startNestingAttachment(t, AttachOptions{})
	client.update(protocol.Control{
		Type: protocol.TypeAttached, NestingSupported: true,
		Nested: []protocol.SessionIdentity{{HostID: "host-b", SessionID: "BBBB"}},
	})
	client.forward([]byte("\x1b[93;5u"))
	client.stop()
}

// The press belonged to the inner client. Holding the key a moment longer must
// not detach this one as well.
func TestAttachIgnoresAKeyHeldWhileTheInnerClientLeaves(t *testing.T) {
	client := startNestingAttachment(t, AttachOptions{})
	client.update(protocol.Control{
		Type: protocol.TypeAttached, NestingSupported: true,
		Nested: []protocol.SessionIdentity{{HostID: "host-b", SessionID: "BBBB"}},
	})
	client.forward([]byte("\x1b[93;5u"))
	client.update(protocol.Control{Type: protocol.TypeNesting, NestingSupported: true})
	client.forward([]byte("\x1b[93;5:2u"))
	client.forward([]byte("\x1b[93;5:3u"))
	client.detach([]byte("\x1b[93;5u")...)
}

func TestAttachForwardsAnEscapePressedByHand(t *testing.T) {
	client := startNestingAttachment(t, AttachOptions{})
	client.update(protocol.Control{Type: protocol.TypeAttached, NestingSupported: true})
	for _, input := range []string{"\x1b", "\x1b[", "\x1b[93;", "\x1b[20"} {
		client.forward([]byte(input))
	}
	client.stop()
}

func TestInputScannerFindsTheKeyWhereverAReadEnds(t *testing.T) {
	for _, test := range []struct {
		claimed byte
		key     string
	}{
		{DefaultDetachKey, "\x1d"},
		{DefaultDetachKey, "\x1b[93;5u"},
		{DefaultDetachKey, "\x1b[93;5:1u"},
		{DefaultDetachKey, "\x1b[93;69u"},           // caps lock
		{DefaultDetachKey, "\x1b[93;133u"},          // num lock
		{DefaultDetachKey, "\x1b[1098::93;5u"},      // Cyrillic layout
		{DefaultDetachKey, "\x1b[53;5u"},            // ctrl+5 sends the same byte
		{DefaultDetachKey, "\x1b[221;27;29;1;8;1_"}, // win32 input mode
		{DefaultLeaveKey, "\x1b[94;5u"},
		{DefaultLeaveKey, "\x1b[54:94;6u"},
		{DefaultLeaveKey, "\x1b[54;5u"}, // ctrl+6
		{0x1f, "\x1b[45;6u"},
		{0x1f, "\x1b[45:95;6u"},
		{0x1f, "\x1b[27;6;95~"},
		{0x1c, "\x1b[92;5u"},
		{0x7f, "\x1b[47;6u"},
		{0x01, "\x1b[97;5u"},
		{0x01, "\x1b[27;5;65~"}, // caps lock with modifyOtherKeys
		{0x1b, "\x1b"},
		{0x1b, "\x1b[91;5u"},
	} {
		// The paste before it ends inside the same reads.
		before := "a\x1b[A\x1b[200~\x1d\x1b[93;5u\x1b[201~\u00e9"
		input := []byte(before + test.key)
		for _, chunks := range splits(input) {
			if test.claimed == ansi.ESC {
				continue // a read that ends after ESC is that key
			}
			got, detached := scanAll([]byte{test.claimed}, chunks)
			if !detached || string(got) != before {
				t.Fatalf("%#x from %q: forwarded %q, detached %t", test.claimed, chunks, got, detached)
			}
		}
		if got, detached := scanAll([]byte{test.claimed}, [][]byte{input}); !detached || string(got) != before {
			t.Fatalf("%#x from %q: forwarded %q, detached %t", test.claimed, input, got, detached)
		}
	}
}

func TestInputScannerLeavesOtherInputAlone(t *testing.T) {
	claimed := []byte{DefaultDetachKey, DefaultLeaveKey, 0x01}
	for _, input := range []string{
		"\x1b[93;1u",             // ] alone
		"\x1b[93;3u",             // alt+]
		"\x1b[93;7u",             // ctrl+alt+]
		"\x1b[93;6u",             // ctrl+shift+]
		"\x1b[93;13u",            // ctrl+super+]
		"\x1b[93;5:2u",           // held down since an earlier press
		"\x1b[93;5:3u",           // the release of an earlier press
		"\x1b[97;6u",             // ctrl+shift+a
		"\x1b[27;5;91~",          // ctrl+[
		"[93;5u",                 // typed text
		"\x1b[93\x1b[A",          // a sequence that never ends
		"\x1b[?93;5u",            // the terminal reporting its keyboard flags
		"\x1b]52;c;WzkzOzV1\x07", // a clipboard reply
		"\x1b[M\x20\x3b\x40",     // an old mouse report
		"\x1b[" + string(bytes.Repeat([]byte("1;"), 200)) + "u",
		"\x1b[200~\x1d\x1b[93;5u\x01\x1b[27;5;93~\x1b\x1b[201~",
		"\x1b[200~first\x1b[201~\x1b[200~\x1d\x1b[201~",
		"\x1b\x1b[A\x1b[I\x1b[O\x1bOA\x1ba\xff\xc3",
	} {
		for _, chunks := range splits([]byte(input)) {
			got, detached := scanAll(claimed, chunks)
			if detached || string(got) != input {
				t.Fatalf("%q: forwarded %q, detached %t", chunks, got, detached)
			}
		}
	}
}

func TestInputScannerForwardsAPasteAtOnce(t *testing.T) {
	var scanner inputScanner
	claimed := []byte{DefaultDetachKey}
	for _, chunk := range []string{"\x1b[200~text", "more\x1b[20", "1~"} {
		got, detached := scanner.scan(claimed, []byte(chunk))
		if detached || string(got) != chunk || scanner.holding() {
			t.Fatalf("paste %q: forwarded %q, detached %t, holding %t", chunk, got, detached, scanner.holding())
		}
	}
	if _, detached := scanner.scan(claimed, []byte{DefaultDetachKey}); !detached {
		t.Fatal("the detach key stayed off after the paste")
	}
}

func FuzzInputScannerKeepsEveryByte(f *testing.F) {
	f.Add([]byte("a\x1b[93;5"), []byte("u\x1b[200~\x1d\x1b[201~"))
	f.Add([]byte("\x1b[1$"), []byte("\x1b[M\x20"))
	f.Fuzz(func(t *testing.T, first, second []byte) {
		got, detached := scanAll([]byte{DefaultDetachKey}, [][]byte{first, second})
		want := append(append([]byte(nil), first...), second...)
		if detached && !bytes.HasPrefix(want, got) || !detached && !bytes.Equal(got, want) {
			t.Fatalf("%q then %q became %q, detached %t", first, second, got, detached)
		}
	})
}

// scanAll feeds each chunk as one read, with the rest arriving in time.
func scanAll(claimed []byte, chunks [][]byte) ([]byte, bool) {
	var scanner inputScanner
	var forwarded []byte
	for _, chunk := range chunks {
		got, detached := scanner.scan(claimed, chunk)
		forwarded = append(forwarded, got...)
		if detached {
			return forwarded, true
		}
	}
	return append(forwarded, scanner.release()...), false
}

// splits returns the input whole, cut once at every byte, and byte by byte.
func splits(input []byte) [][][]byte {
	all := [][][]byte{{input}}
	var single [][]byte
	for at := range input {
		all = append(all, [][]byte{input[:at], input[at:]})
		single = append(single, input[at:at+1])
	}
	return append(all, single)
}

func TestInputRelayWaitsForTheRestOfASequence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		relay, sent := scannerRelay()
		relay.forward([]byte("x\x1b[93"), false)
		sent.expect(t, "x")
		if !relay.forward([]byte(";5u"), false) {
			t.Fatal("a key split over two reads did not detach")
		}

		relay, sent = scannerRelay()
		relay.forward([]byte("\x1b"), false)
		synctest.Wait()
		sent.expect(t, "")
		waitForRelease()
		sent.expect(t, "\x1b")
		// What follows later is typed text, not the rest of a key.
		if relay.forward([]byte("[93;5u"), false) {
			t.Fatal("text typed after Escape detached")
		}
		sent.expect(t, "\x1b[93;5u")
	})
}

func TestInputRelayHoldsNoByteLongerThanTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		relay, sent := scannerRelay()
		relay.forward([]byte("\x1b"), false)
		time.Sleep(keySequenceWait - time.Millisecond)
		relay.forward([]byte("["), false)
		time.Sleep(time.Millisecond)
		synctest.Wait()
		sent.expect(t, "\x1b[")

		// A sequence that starts later has a wait of its own.
		relay, sent = scannerRelay()
		relay.forward([]byte("\x1b"), false)
		time.Sleep(keySequenceWait - time.Millisecond)
		relay.forward([]byte("[A\x1b[93"), false)
		time.Sleep(keySequenceWait - time.Millisecond)
		synctest.Wait()
		sent.expect(t, "\x1b[A")
		if !relay.forward([]byte(";5u"), false) {
			t.Fatal("the wait of an earlier sequence cut off the detach key")
		}
	})
}

// A takeover of the outer session replaces only the client that was forwarding
// the paste. The inner client keeps running and never sees the end of it.
func TestInputRelayDetachesAfterATakeoverCutOffAPaste(t *testing.T) {
	for _, key := range []string{"\x1d", "\x1b[93;5u"} {
		synctest.Test(t, func(t *testing.T) {
			inner, sent := scannerRelay()
			detached := false
			inner.detach = func() { detached = true }
			outer := func() *attachmentInputRelay {
				relay, _ := scannerRelay()
				relay.keys.nested, relay.keys.supported = true, true
				relay.send = func(frame protocol.Frame) error {
					inner.forward(frame.Payload, false)
					return nil
				}
				return relay
			}
			before := outer()
			before.forward([]byte("\x1b[200~first"), false)
			before.forward([]byte("second"), false)

			after := outer()
			// Pressing the key again and again must not keep the paste alive.
			for range 3 {
				time.Sleep(abandonedPasteWait/2 - time.Millisecond)
				if detached {
					t.Fatalf("%q detached while the paste could still go on", key)
				}
				after.forward([]byte(key), false)
			}
			waitForRelease()
			if !detached {
				t.Fatalf("%q never detached the inner client", key)
			}
			sent.expect(t, "\x1b[200~firstsecond"+key+key)
		})
	}
}

// The inner client may read the key in pieces, however its terminal cut it.
func TestInputRelayDetachesFromACutOffPasteWhereverAReadEnds(t *testing.T) {
	const paste = "\x1b[200~text"
	for _, key := range []string{"\x1d", "\x1b[93;5u", "\x1b[27;5;93~"} {
		for _, chunks := range splits([]byte(key)) {
			synctest.Test(t, func(t *testing.T) {
				relay, _ := scannerRelay()
				detached := false
				relay.detach = func() { detached = true }
				relay.forward([]byte(paste), false)
				// A press while the paste could still go on must not keep it alive.
				time.Sleep(abandonedPasteWait - time.Millisecond)
				forwardAll(t, relay, chunks)
				waitForRelease()
				if detached {
					t.Fatalf("%q detached while the paste could still go on", chunks)
				}
				forwardAll(t, relay, chunks)
				waitForRelease()
				if !detached {
					t.Fatalf("%q did not detach after the paste was cut off", chunks)
				}
				if relay.forward([]byte{DefaultDetachKey}, true) {
					t.Fatal("input after the detach detached again")
				}
			})
		}
	}
}

// A paste can stall right before the detach key. What follows at once shows that
// it goes on, wherever the reads end, and nothing of it may be lost or moved.
func TestInputRelayKeepsAPasteThatGoesOnAfterTheKey(t *testing.T) {
	const paste = "\x1b[200~text"
	for _, rest := range []string{
		"\x1d", "\x1dmore\x1b[201~", "\x1b[93;5umore", "\x1b[93;5u\x1b[201~", "\x1b[27;5;93~\x1b[93;5u",
		"\x1b[93;5u\x1b[93;5:3umore", "\x1b[93;5u\x1b[93",
	} {
		rest += "\x1b[201~"
		for _, chunks := range splits([]byte(rest)) {
			synctest.Test(t, func(t *testing.T) {
				relay, sent := scannerRelay()
				relay.detach = func() { t.Errorf("%q of a paste detached", chunks) }
				relay.forward([]byte(paste), false)
				time.Sleep(2 * abandonedPasteWait)
				start := time.Now()
				forwardAll(t, relay, chunks)
				if time.Since(start) != 0 {
					t.Error("forwarding waited")
				}
				sent.expect(t, paste+rest)
				waitForRelease()
				sent.expect(t, paste+rest)
			})
		}
	}
}

func TestInputRelayDecidesAboutAKeyAfterASilentPaste(t *testing.T) {
	const paste, key = "\x1b[200~text", "\x1b[93;5u"
	for _, test := range []struct {
		name string
		do   func(*testing.T, *attachmentInputRelay)
		// detach by the timer, or by the reader's next or last input.
		timer, reader bool
	}{
		{name: "quiet", timer: true, do: func(*testing.T, *attachmentInputRelay) {}},
		{name: "repeated and released", timer: true, do: func(t *testing.T, relay *attachmentInputRelay) {
			forwardAll(t, relay, [][]byte{[]byte("\x1b[93;5:2u\x1b[93;5:3u")})
		}},
		{name: "late timer", reader: true, do: func(_ *testing.T, relay *attachmentInputRelay) {
			relay.scanner.heldAt = relay.scanner.heldAt.Add(-keySequenceWait)
		}},
		{name: "input ends", reader: true, do: func(*testing.T, *attachmentInputRelay) {}},
		{name: "reconnect", do: func(t *testing.T, relay *attachmentInputRelay) {
			if err := relay.reset(); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				relay, sent := scannerRelay()
				detaches := 0
				relay.detach = func() { detaches++ }
				relay.forward([]byte(paste), false)
				time.Sleep(abandonedPasteWait)
				forwardAll(t, relay, [][]byte{[]byte(key)})
				test.do(t, relay)
				if test.reader && !relay.forward(nil, true) {
					t.Error("the reader did not detach")
				}
				waitForRelease()
				relay.detaching.Wait()
				if want := map[bool]int{true: 1}[test.timer]; detaches != want {
					t.Errorf("the timer detached %d times, want %d", detaches, want)
				}
				sent.expect(t, paste)
			})
		})
	}
}

// The reader blocks in the terminal while the timer decides.
func TestAttachDetachesFromACutOffPaste(t *testing.T) {
	client := startNestingAttachment(t, AttachOptions{})
	client.update(protocol.Control{Type: protocol.TypeAttached, NestingSupported: true})
	client.forward([]byte("\x1b[200~text"))
	time.Sleep(abandonedPasteWait)
	client.detach([]byte("\x1b[93;5u")...)
}

// Pieces of a key that arrive apart are pasted text, and so end the silence.
func TestInputRelayKeepsPastedKeyPiecesWhole(t *testing.T) {
	for _, test := range []struct {
		name   string
		pause  time.Duration
		chunks []string
	}{
		{name: "rest too late", pause: keySequenceWait, chunks: []string{"\x1b[93;", "5u"}},
		{name: "key after a lone start", pause: keySequenceWait, chunks: []string{"\x1b[93;", "\x1b[93;5u"}},
		{name: "more text in the last read", chunks: []string{"\x1b[93;", "5u more"}},
		{name: "text before the start", chunks: []string{"more \x1b[93;", "5u"}},
		{name: "another key", chunks: []string{"\x1b[93;", "6u", "\x1d"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				relay, sent := scannerRelay()
				relay.forward([]byte("\x1b[200~text"), false)
				time.Sleep(2 * abandonedPasteWait)
				for _, chunk := range test.chunks {
					if relay.forward([]byte(chunk), false) {
						t.Fatalf("%q of the paste %q detached", chunk, test.chunks)
					}
					time.Sleep(test.pause)
				}
				relay.forward([]byte("\x1b[201~"), false)
				sent.expect(t, "\x1b[200~text"+strings.Join(test.chunks, "")+"\x1b[201~")
				if !relay.forward([]byte{DefaultDetachKey}, false) {
					t.Fatal("the detach key stayed off after the paste")
				}
			})
		})
	}
}

func forwardAll(t *testing.T, relay *attachmentInputRelay, chunks [][]byte) {
	t.Helper()
	for _, chunk := range chunks {
		if len(chunk) > 0 && relay.forward(chunk, false) {
			t.Fatalf("%q of %q detached at once", chunk, chunks)
		}
	}
}

func TestInputRelayKeepsASlowPasteWhole(t *testing.T) {
	for _, chunks := range [][]string{
		{"\x1b[200~first", "\x1d second", "third \x1b[93;5u", "\x1d\x1d", "\x1b[93;5u\x1b[201~"},
		{"\x1b[200~first\x1b[2", "01~"},
		{"\x1b[200~first\x1b", "[93;5u", "\x1b[93;5", "u\x1b[201", "~"},
	} {
		synctest.Test(t, func(t *testing.T) {
			relay, sent := scannerRelay()
			for _, chunk := range chunks {
				if relay.forward([]byte(chunk), false) {
					t.Fatalf("%q of the paste %q detached", chunk, chunks)
				}
				time.Sleep(2 * abandonedPasteWait)
			}
			sent.expect(t, strings.Join(chunks, ""))
			if !relay.forward([]byte{DefaultDetachKey}, false) {
				t.Fatalf("the detach key stayed off after the paste %q", chunks)
			}
		})
	}
}

// The timer cannot run while a send blocks, so the input read next can arrive
// before it. An Escape that waited long enough is still a key of its own.
func TestInputRelayEndsAnOverdueWaitBeforeTheNextInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		relay, sent := scannerRelay()
		relay.send = func(frame protocol.Frame) error {
			if string(frame.Payload) == "x" {
				time.Sleep(2 * keySequenceWait)
			}
			return sent.send(frame)
		}
		if relay.forward([]byte("x\x1b"), false) || relay.forward([]byte("[93;5u"), false) {
			t.Fatal("an Escape and later text detached")
		}
		waitForRelease()
		sent.expect(t, "x\x1b[93;5u")
	})
}

func TestInputRelaySendsHeldInputWhenTheInputEnds(t *testing.T) {
	relay, sent := scannerRelay()
	relay.forward([]byte("bye\x1b"), true)
	sent.expect(t, "bye\x1b")
}

func TestInputRelayResetDropsHeldInputAndAnOpenPaste(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		relay, sent := scannerRelay()
		relay.forward([]byte("\x1b[9"), false)
		if err := relay.reset(); err != nil {
			t.Fatal(err)
		}
		waitForRelease()
		sent.expect(t, "")
		relay.forward([]byte("\x1b[200~"), false)
		if err := relay.reset(); err != nil {
			t.Fatal(err)
		}
		if !relay.forward([]byte{DefaultDetachKey}, false) {
			t.Fatal("a paste cut off by a reconnect left the detach key off")
		}
	})
}

func TestInputRelayPassesRawInputThroughAtOnce(t *testing.T) {
	relay, sent := scannerRelay()
	relay.keys = newAttachmentKeys(AttachOptions{Raw: true}, 0, false, false)
	input := "\x1d\x1b[93;5u\x1b"
	if relay.forward([]byte(input), false) {
		t.Fatal("raw input detached")
	}
	sent.expect(t, input)
}

// sentInput records what the session received, from the reader and the timer.
type sentInput struct {
	mu    sync.Mutex
	bytes []byte
}

func (s *sentInput) send(frame protocol.Frame) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bytes = append(s.bytes, frame.Payload...)
	return nil
}

func (s *sentInput) expect(t *testing.T, want string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if string(s.bytes) != want {
		t.Fatalf("session received %q, want %q", s.bytes, want)
	}
}

func scannerRelay() (*attachmentInputRelay, *sentInput) {
	sent := new(sentInput)
	return &attachmentInputRelay{
		keys: newAttachmentKeys(AttachOptions{}, 0, false, false),
		send: sent.send,
		terminal: AttachTerminal{
			Input: bytes.NewReader(nil), Output: io.Discard, CancelInput: func() {}, ResetInput: func() error { return nil },
		},
	}, sent
}

func waitForRelease() {
	time.Sleep(2 * keySequenceWait)
	synctest.Wait()
}
