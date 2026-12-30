package terminal

import (
	"strings"
	"testing"
)

func TestModeTrackerUndoesWhatTheSessionChanged(t *testing.T) {
	t.Parallel()

	for _, row := range []struct {
		name   string
		output string
		want   string
	}{
		{"plain output", "$ ls\r\nfile\r\n\x1b[31mred\x1b[2J\x1b[3;4H", ""},
		{"focus reports", "\x1b[?1004h", "\x1b[?1004l"},
		{"modes set together", "\x1b[?1000;1006;2004h", "\x1b[?1000l\x1b[?1006l\x1b[?2004l"},
		{"modes the program closed itself", "\x1b[?1004h\x1b[?25l\x1b[>1u\x1b[?25h\x1b[<u\x1b[?1004l", ""},
		{"hidden cursor and no wrap", "\x1b[?25l\x1b[?7l", "\x1b[?7h\x1b[?25h"},
		{"reports sent unasked", "\x1b[?2031h\x1b[?2048h\x1b[?5522h", "\x1b[?2031l\x1b[?2048l\x1b[?5522l"},
		{"cursor keys and keypad", "\x1b[?1h\x1b=", "\x1b[?1l\x1b>"},
		{"keypad through its mode", "\x1b[?66h", "\x1b>"},
		{"keypad closed", "\x1b=\x1b>", ""},
		{"ansi modes", "\x1b[4h\x1b[20h\x1b[12l", "\x1b[4l\x1b[12h\x1b[20l"},
		{"grapheme clustering is left alone", "\x1b[?2027h", ""},
		{"modifyOtherKeys", "\x1b[>4;2m", "\x1b[>4m"},
		{"modifyOtherKeys closed by vim", "\x1b[>4;2m\x1b[>4;m", ""},
		{"scroll region", "\x1b[1;20r", "\x1b7\x1b[r\x1b8"},
		{"scroll region closed", "\x1b[1;20r\x1b[r", ""},
		{"cursor shape", "\x1b[6 q", "\x1b[0 q"},

		{"kitty pushed", "\x1b[>1u", "\x1b[<1u"},
		{"kitty pushed twice, popped once", "\x1b[>1u\x1b[>5u\x1b[<u", "\x1b[<1u"},
		{"kitty set without a push", "\x1b[=5;1u", "\x1b[=5;3u"},
		{"kitty flags added and removed", "\x1b[=5;2u\x1b[=1;3u", "\x1b[=4;3u"},
		{"kitty set inside a pushed entry", "\x1b[>1u\x1b[=31u", "\x1b[<1u"},
		{"kitty popped past the start", "\x1b[=1u\x1b[>1u\x1b[<9u", ""},
		{"kitty queried", "\x1b[?u", ""},

		{"alternate screen", "\x1b[?1049h", "\x1b[?1049l"},
		{"alternate screen left", "\x1b[?1049h\x1b[?1049l", ""},
		{"older alternate screens", "\x1b[?47h\x1b[?47l\x1b[?1047h", "\x1b[?1047l"},
		{"kitty on both screens", "\x1b[>1u\x1b[?1049h\x1b[>3u\x1b[>7u", "\x1b[<2u\x1b[?1049l\x1b[<1u"},
		{"kitty on the screen that was left", "\x1b[?1049h\x1b[>3u\x1b[?1049l", ""},

		{"mode saved, closed and restored", "\x1b[?1004h\x1b[?1004s\x1b[?1004l\x1b[?1004r", "\x1b[?1004l"},
		{"normal mode saved and restored", "\x1b[?1004s\x1b[?1004h\x1b[?1004r", ""},
		{"modes saved together", "\x1b[?1000;25;66l\x1b[?1000;25;66s\x1b[?1000;25;66h\x1b[?1000;25;66r", "\x1b[?25h"},
		{"mode restored twice", "\x1b[?1004h\x1b[?1004s\x1b[?1004r\x1b[?1004l\x1b[?1004r", "\x1b[?1004l"},
		{"mode restored that was never saved", "\x1b[?1004h\x1b[?1004r", "\x1b[?1004l"},
		{"alternate screen saved and restored", "\x1b[?1049h\x1b[?1049s\x1b[?1049l\x1b[?1049r", "\x1b[?1049l"},
		// kitty ignores saving and restoring the screen, so each of these can end on
		// either one. Popping there could remove flags the session never set.
		{"main screen saved and restored", "\x1b[?1049s\x1b[?1049h\x1b[?1049r", "\x1b[?1049l"},
		{"kitty on a restored alternate screen", "\x1b[?1049h\x1b[>7u\x1b[?1049s\x1b[?1049l\x1b[?1049r", "\x1b[?1049l"},
		{"kitty after a restored main screen", "\x1b[?1049s\x1b[?1049h\x1b[?1049r\x1b[>7u", "\x1b[?1049l"},
		{"kitty popped after a restore", "\x1b[>1u\x1b[?1049s\x1b[?1049h\x1b[?1049r\x1b[<1u", "\x1b[?1049l"},
		{"kitty after the restored screen was left", "\x1b[?1049s\x1b[?1049h\x1b[?1049r\x1b[?1049l\x1b[>7u", "\x1b[<1u"},
		{"main screen restored without a change", "\x1b[?1049s\x1b[?1049r\x1b[>7u", "\x1b[<1u"},
		{"saved mode forgotten by a full reset", "\x1b[?1004h\x1b[?1004s\x1bc\x1b[?1004r", ""},

		{"full reset", "\x1b[?1049h\x1b[>1u\x1b[?1004h\x1b[6 q\x1bc", ""},
		{"a title that looks like a mode", "\x1b]0;[?1004h\x07", ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			output := "before \u00e9" + row.output + "after"
			for split := range len(output) + 1 {
				tracker := NewModeTracker()
				tracker.Observe([]byte(output[:split]))
				tracker.Observe([]byte(output[split:]))
				if got := tracker.Restore(); got != row.want+resetPen {
					t.Fatalf("cut at %d: Restore() = %q, want %q", split, got, row.want+resetPen)
				}
			}
		})
	}
}

func TestModeTrackerRestoreLeavesNothingToUndo(t *testing.T) {
	t.Parallel()

	tracker := NewModeTracker()
	var changes strings.Builder
	for _, known := range shellModes {
		opposite := shellMode{known.mode, known.changed()}
		changes.WriteString(opposite.restore())
	}
	changes.WriteString("\x1b=\x1b[?1049h\x1b[>1u\x1b[=3u\x1b[>4;2m\x1b[2;5r\x1b[2 q")
	tracker.Observe([]byte(changes.String()))
	tracker.Observe([]byte(tracker.Restore()))
	if got := tracker.Restore(); got != resetPen {
		t.Fatalf("after its own Restore() the tracker still undoes %q", got)
	}
}

func BenchmarkModeTracker(b *testing.B) {
	frame := []byte(strings.Repeat("\x1b[38;2;1;2;3mcolour\x1b[0m and some plain text\r\n", 700))
	tracker := NewModeTracker()
	b.SetBytes(int64(len(frame)))
	b.ReportAllocs()
	for b.Loop() {
		tracker.Observe(frame)
	}
}
