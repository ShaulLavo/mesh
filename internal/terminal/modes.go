package terminal

import (
	"bytes"
	"strings"

	"github.com/charmbracelet/x/ansi"
	ansiparser "github.com/charmbracelet/x/ansi/parser"
)

// modeAltScreenLegacy is the first alternate-screen mode, which x/ansi does not name.
const modeAltScreenLegacy = ansi.DECMode(47)

// modePasteEvents makes kitty announce a paste as an OSC 5522 report.
const modePasteEvents = ansi.DECMode(5522)

const (
	resetCursorStyle = "\x1b[0 q"
	// Setting the margins homes the cursor, so keep it around the reset.
	resetMargins = ansi.SaveCursor + "\x1b[r" + ansi.RestoreCursor
	// resetPen covers what later text is drawn with: colours, hyperlink and
	// character set. It changes nothing in a terminal that is already normal.
	resetPen = resetStyle + "\x1b]8;;\x1b\\" + "\x0f\x1b(B"
)

type shellMode struct {
	mode ansi.Mode
	// normal is the state a shell expects.
	normal ansi.ModeSetting
}

// shellModes are the modes that disturb a shell when a program leaves them
// changed. A mode whose usual state differs between terminals and does no harm,
// such as grapheme clustering (2027), stays as the program left it.
var shellModes = []shellMode{
	{ansi.ModeKeyboardAction, ansi.ModeReset},
	{ansi.ModeInsertReplace, ansi.ModeReset},
	{ansi.ModeSendReceive, ansi.ModeSet},
	{ansi.ModeLineFeedNewLine, ansi.ModeReset},
	{ansi.ModeCursorKeys, ansi.ModeReset},
	{ansi.DECMode(5), ansi.ModeReset}, // reverse video
	{ansi.ModeOrigin, ansi.ModeReset},
	{ansi.ModeAutoWrap, ansi.ModeSet},
	{ansi.ModeMouseX10, ansi.ModeReset},
	{ansi.ModeTextCursorEnable, ansi.ModeSet},
	{ansi.ModeNumericKeypad, ansi.ModeReset},
	{ansi.ModeBackarrowKey, ansi.ModeReset},
	{ansi.ModeLeftRightMargin, ansi.ModeReset},
	{ansi.ModeMouseNormal, ansi.ModeReset},
	{ansi.ModeMouseHighlight, ansi.ModeReset},
	{ansi.ModeMouseButtonEvent, ansi.ModeReset},
	{ansi.ModeMouseAnyEvent, ansi.ModeReset},
	{ansi.ModeFocusEvent, ansi.ModeReset},
	{ansi.ModeMouseExtUtf8, ansi.ModeReset},
	{ansi.ModeMouseExtSgr, ansi.ModeReset},
	{ansi.ModeMouseExtUrxvt, ansi.ModeReset},
	{ansi.ModeMouseExtSgrPixel, ansi.ModeReset},
	{ansi.ModeBracketedPaste, ansi.ModeReset},
	{ansi.ModeSynchronizedOutput, ansi.ModeReset},
	{ansi.ModeLightDark, ansi.ModeReset},
	{ansi.ModeInBandResize, ansi.ModeReset},
	{modePasteEvents, ansi.ModeReset},
	{ansi.ModeWin32Input, ansi.ModeReset},
}

// ModeTracker follows the modes that session output switches on in the terminal
// it is written to. A client that leaves a running session, or loses it, gets no
// closing sequences from the program, so it writes Restore itself.
type ModeTracker struct {
	parser *ansi.Parser
	state  changedModes
}

type changedModes struct {
	// modes holds the shellModes that are not in their normal state.
	modes map[ansi.Mode]struct{}
	// saved holds the modes the program told the terminal to remember.
	saved map[ansi.Mode]ansi.ModeSetting
	// altScreen is the mode that entered the alternate screen, or nil. Leaving
	// it moves the cursor, so a session that never entered must not be pulled out.
	altScreen ansi.Mode
	// screenUnsure follows a restored altScreen mode. Not every terminal restores
	// it (kitty does not), so the session can be on either screen.
	screenUnsure    bool
	keyboards       [2]keyboardStack
	modifyOtherKeys bool
	margins         bool
	cursorStyle     bool
}

// keyboardStack is one screen's share of the kitty keyboard protocol. Terminals
// keep a separate stack for the main and the alternate screen.
type keyboardStack struct {
	pushed int
	// flags were switched on without a push and outlive every pop.
	flags int
}

// NewModeTracker returns a tracker for a terminal in its present state.
func NewModeTracker() *ModeTracker {
	t := &ModeTracker{parser: ansi.NewParser()}
	t.parser.SetDataSize(1)
	t.parser.SetHandler(ansi.Handler{HandleCsi: t.handleCSI, HandleEsc: t.handleEsc})
	t.reset()
	return t
}

func (t *ModeTracker) reset() {
	t.state = changedModes{modes: make(map[ansi.Mode]struct{}), saved: make(map[ansi.Mode]ansi.ModeSetting)}
}

// Observe folds one chunk of output into the tracker. Chunks may end anywhere,
// also inside a sequence.
func (t *ModeTracker) Observe(chunk []byte) {
	for len(chunk) > 0 {
		if t.parser.State() == ansiparser.GroundState {
			// Plain text is most of the output and holds nothing of interest.
			start := bytes.IndexByte(chunk, ansi.ESC)
			if start < 0 {
				return
			}
			chunk = chunk[start:]
		}
		t.parser.Advance(chunk[0])
		chunk = chunk[1:]
	}
}

// Restore returns the output that undoes what the session switched on. Modes the
// session did not touch keep the state the terminal had before.
func (t *ModeTracker) Restore() string {
	var out strings.Builder
	if t.state.altScreen != nil {
		// This screen's keyboard flags are out of reach once it is left. On the
		// main screen the same sequence would remove flags the session never set.
		if !t.state.screenUnsure {
			out.WriteString(t.state.keyboards[1].restore())
		}
		out.WriteString(ansi.ResetMode(t.state.altScreen))
	}
	out.WriteString(t.state.keyboards[0].restore())
	if t.state.modifyOtherKeys {
		out.WriteString(ansi.ResetModifyOtherKeys)
	}
	for _, mode := range shellModes {
		if _, changed := t.state.modes[mode.mode]; changed {
			out.WriteString(mode.restore())
		}
	}
	if t.state.margins {
		out.WriteString(resetMargins)
	}
	if t.state.cursorStyle {
		out.WriteString(resetCursorStyle)
	}
	out.WriteString(resetPen)
	return out.String()
}

func (m shellMode) restore() string {
	if m.mode == ansi.ModeNumericKeypad {
		return ansi.KeypadNumericMode // understood by more terminals than mode 66
	}
	if m.normal == ansi.ModeSet {
		return ansi.SetMode(m.mode)
	}
	return ansi.ResetMode(m.mode)
}

func (m shellMode) changed() ansi.ModeSetting {
	if m.normal == ansi.ModeSet {
		return ansi.ModeReset
	}
	return ansi.ModeSet
}

func (k keyboardStack) restore() string {
	var out string
	if k.pushed > 0 {
		out = ansi.PopKittyKeyboard(k.pushed)
	}
	if k.flags != 0 {
		out += ansi.KittyKeyboard(k.flags, kittyRemoveFlags)
	}
	return out
}

func (t *ModeTracker) handleEsc(cmd ansi.Cmd) {
	if cmd.Intermediate() != 0 {
		return
	}
	switch cmd.Final() {
	case '=':
		t.setMode(ansi.ModeNumericKeypad, ansi.ModeSet)
	case '>':
		t.setMode(ansi.ModeNumericKeypad, ansi.ModeReset)
	case 'c': // a full terminal reset leaves nothing to undo
		t.reset()
	}
}

func (t *ModeTracker) handleCSI(cmd ansi.Cmd, params ansi.Params) {
	switch cmd {
	case ansi.Cmd(ansi.Command(0, 0, 'h')), ansi.Cmd(ansi.Command('?', 0, 'h')):
		t.setModes(cmd, params, ansi.ModeSet)
	case ansi.Cmd(ansi.Command(0, 0, 'l')), ansi.Cmd(ansi.Command('?', 0, 'l')):
		t.setModes(cmd, params, ansi.ModeReset)
	case ansi.Cmd(ansi.Command('?', 0, 's')):
		t.saveModes(params)
	case ansi.Cmd(ansi.Command('?', 0, 'r')):
		t.restoreModes(params)
	case ansi.Cmd(ansi.Command('>', 0, 'u')):
		t.keyboard().pushed++
	case ansi.Cmd(ansi.Command('<', 0, 'u')):
		count, _, _ := params.Param(0, 1)
		t.keyboard().pop(count)
		if t.state.screenUnsure {
			t.state.keyboards[0].pop(count)
		}
	case ansi.Cmd(ansi.Command('=', 0, 'u')):
		flags, _, _ := params.Param(0, 0)
		how, _, _ := params.Param(1, kittyReplaceFlags)
		t.keyboard().set(flags, how)
	case ansi.Cmd(ansi.Command('>', 0, 'm')):
		t.setKeyModifiers(params)
	case ansi.Cmd(ansi.Command(0, 0, 'r')):
		top, _, _ := params.Param(0, 0)
		bottom, _, _ := params.Param(1, 0)
		t.state.margins = top != 0 || bottom != 0
	case ansi.Cmd(ansi.Command(0, ' ', 'q')):
		style, _, _ := params.Param(0, 0)
		t.state.cursorStyle = style != 0
	}
}

func (t *ModeTracker) setModes(cmd ansi.Cmd, params ansi.Params, setting ansi.ModeSetting) {
	for _, param := range params {
		if cmd.Prefix() == '?' {
			t.setMode(ansi.DECMode(param.Param(0)), setting)
			continue
		}
		t.setMode(ansi.ANSIMode(param.Param(0)), setting)
	}
}

func (t *ModeTracker) saveModes(params ansi.Params) {
	for _, param := range params {
		mode := ansi.DECMode(param.Param(0))
		if setting, known := t.setting(mode); known {
			t.state.saved[mode] = setting
		}
	}
}

// restoreModes leaves a mode alone that the session never saved. Undoing it once
// too often does no harm.
func (t *ModeTracker) restoreModes(params ansi.Params) {
	for _, param := range params {
		mode := ansi.DECMode(param.Param(0))
		setting, saved := t.state.saved[mode]
		if !saved {
			continue
		}
		if isAltScreen(mode) {
			t.restoreScreen(mode, setting)
			continue
		}
		t.setMode(mode, setting)
	}
}

// restoreScreen assumes the alternate screen when a restore may have changed the
// screen: leaving it once too often is better than leaving the shell on it.
func (t *ModeTracker) restoreScreen(mode ansi.Mode, saved ansi.ModeSetting) {
	if present, _ := t.setting(mode); present == saved {
		return
	}
	t.state.altScreen, t.state.screenUnsure = mode, true
}

func isAltScreen(mode ansi.Mode) bool {
	return mode == modeAltScreenLegacy || mode == ansi.ModeAltScreen || mode == ansi.ModeAltScreenSaveCursor
}

// setting returns the present state of a mode the tracker follows.
func (t *ModeTracker) setting(mode ansi.Mode) (ansi.ModeSetting, bool) {
	if isAltScreen(mode) {
		if t.state.altScreen == mode {
			return ansi.ModeSet, true
		}
		return ansi.ModeReset, true
	}
	for _, known := range shellModes {
		if known.mode != mode {
			continue
		}
		if _, changed := t.state.modes[mode]; changed {
			return known.changed(), true
		}
		return known.normal, true
	}
	return ansi.ModeNotRecognized, false
}

func (t *ModeTracker) setMode(mode ansi.Mode, setting ansi.ModeSetting) {
	if isAltScreen(mode) {
		t.state.altScreen, t.state.screenUnsure = nil, false
		if setting == ansi.ModeSet {
			t.state.altScreen = mode
		}
		return
	}
	for _, known := range shellModes {
		if known.mode != mode {
			continue
		}
		if known.normal == setting {
			delete(t.state.modes, mode)
			return
		}
		t.state.modes[mode] = struct{}{}
		return
	}
}

// xtermModifyOtherKeys is the XTMODKEYS resource that changes how ordinary keys
// are sent.
const xtermModifyOtherKeys = 4

func (t *ModeTracker) setKeyModifiers(params ansi.Params) {
	resource, _, given := params.Param(0, 0)
	if !given {
		t.state.modifyOtherKeys = false
		return
	}
	if resource == xtermModifyOtherKeys {
		value, _, _ := params.Param(1, 0)
		t.state.modifyOtherKeys = value > 0
	}
}

func (t *ModeTracker) keyboard() *keyboardStack {
	if t.state.altScreen != nil {
		return &t.state.keyboards[1]
	}
	return &t.state.keyboards[0]
}

// How CSI = flags ; how u combines flags with the ones already on.
const (
	kittyReplaceFlags = 1
	kittyAddFlags     = 2
	kittyRemoveFlags  = 3
)

func (k *keyboardStack) pop(count int) {
	k.pushed -= count
	if k.pushed < 0 {
		// The terminal ran out of entries as well and switched every flag off.
		*k = keyboardStack{}
	}
}

func (k *keyboardStack) set(flags, how int) {
	if k.pushed > 0 {
		return // this changes the pushed entry, which goes away with its pop
	}
	switch how {
	case kittyReplaceFlags:
		k.flags = flags
	case kittyAddFlags:
		k.flags |= flags
	case kittyRemoveFlags:
		k.flags &^= flags
	}
}
