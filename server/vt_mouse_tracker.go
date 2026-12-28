package main

import "bytes"

// vtMouseModeTracker incrementally scans a PTY VT output stream across arbitrary chunk
// boundaries to track alternate screen buffer (?1049/?1047/?47), explicit DECSET/DECRST
// mouse tracking (1000/1002/1003), and hard terminal reset (RIS \x1bc).
//
// Shared across Windows and Unix so Restore() can reliably clear mouse tracking and
// exit alternate screen on abrupt detach or TUI termination.
type vtMouseModeTracker struct {
	state        int // 0=normal, 1=ESC, 2=CSI, 3=OSC, 4=OSC_ESC, 5=DCS/APC/PM/SOS, 6=DCS_ESC
	csiBuf       []byte
	csiOverflow  bool
	skipLen      int
	altScreen    bool // ?1049 / ?1047 / ?47 alternate screen buffer active
	trackingMode int  // 0 (off) | 1000 | 1002 | 1003 (if explicitly forwarded by PTY)
}

func (t *vtMouseModeTracker) AltScreen() bool {
	return t.altScreen
}

func (t *vtMouseModeTracker) ExplicitMouse() bool {
	return t.trackingMode != 0
}

func (t *vtMouseModeTracker) Reset() {
	t.state = 0
	t.csiBuf = t.csiBuf[:0]
	t.csiOverflow = false
	t.skipLen = 0
	t.altScreen = false
	t.trackingMode = 0
}

func (t *vtMouseModeTracker) handleEscDispatch(b byte) {
	switch b {
	case '[':
		t.state = 2
		t.csiBuf = t.csiBuf[:0]
		t.csiOverflow = false
	case 'c':
		// RIS (Full Reset) exits alternate screen and clears mouse tracking modes.
		t.altScreen = false
		t.trackingMode = 0
		t.state = 0
	case ']':
		t.state = 3
		t.skipLen = 0
	case 'P', 'X', '^', '_':
		// DCS, SOS, PM, APC string sequences: ignore payload until ST.
		t.state = 5
		t.skipLen = 0
	case 0x1b:
		t.state = 1
	default:
		t.state = 0
	}
}

func (t *vtMouseModeTracker) Feed(p []byte) {
	if len(p) == 0 {
		return
	}
	if t.state == 0 && bytes.IndexByte(p, 0x1b) < 0 {
		return
	}
	for _, b := range p {
		switch t.state {
		case 0: // normal
			if b == 0x1b {
				t.state = 1
			}
		case 1: // saw ESC
			t.handleEscDispatch(b)
		case 2: // inside CSI
			switch {
			case b >= 0x20 && b <= 0x3F:
				if !t.csiOverflow {
					if len(t.csiBuf) < 64 {
						t.csiBuf = append(t.csiBuf, b)
					} else {
						t.csiOverflow = true
						t.csiBuf = t.csiBuf[:0]
					}
				}
			case b >= 0x40 && b <= 0x7E:
				if !t.csiOverflow {
					t.handleCSI(t.csiBuf, b)
				}
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = 0
			case b == 0x1b:
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = 1
			case b == 0x18 || b == 0x1a:
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = 0
			case b < 0x20:
				// Per ECMA-48, C0 controls execute without aborting CSI.
			default:
				t.csiBuf = t.csiBuf[:0]
				t.csiOverflow = false
				t.state = 0
			}
		case 3: // inside OSC
			if b == 0x07 || b == 0x18 || b == 0x1a {
				t.state = 0
				t.skipLen = 0
			} else if b == 0x1b {
				t.state = 4
			} else {
				t.skipLen++
				if t.skipLen > 4096 {
					t.state = 0
					t.skipLen = 0
				}
			}
		case 4: // saw ESC inside OSC
			t.skipLen = 0
			if b == '\\' {
				t.state = 0
			} else {
				t.handleEscDispatch(b)
			}
		case 5: // inside DCS/SOS/PM/APC
			if b == 0x18 || b == 0x1a {
				t.state = 0
				t.skipLen = 0
			} else if b == 0x1b {
				t.state = 6
			} else {
				t.skipLen++
				if t.skipLen > 4096 {
					t.state = 0
					t.skipLen = 0
				}
			}
		case 6: // saw ESC inside DCS/SOS/PM/APC
			t.skipLen = 0
			if b == '\\' {
				t.state = 0
			} else {
				t.handleEscDispatch(b)
			}
		}
	}
}

func (t *vtMouseModeTracker) handleCSI(params []byte, final byte) {
	if (final != 'h' && final != 'l') || len(params) < 2 || params[0] != '?' {
		return
	}
	enable := final == 'h'
	// Validate DEC private mode parameter list: only digits and ';' allowed after '?'.
	for i := 1; i < len(params); i++ {
		c := params[i]
		if (c < '0' || c > '9') && c != ';' {
			return
		}
	}
	val := 0
	hasDigit := false
	applyParam := func(p int) {
		switch p {
		case 47, 1047, 1049:
			t.altScreen = enable
		case 1000, 1002, 1003:
			// Matches Windows Terminal TerminalInput::SetInputMode: tracking modes are
			// mutually exclusive, and resetting any clears active tracking.
			if enable {
				t.trackingMode = p
			} else {
				t.trackingMode = 0
			}
		}
	}
	for i := 1; i < len(params); i++ {
		c := params[i]
		if c == ';' {
			if hasDigit {
				applyParam(val)
				val = 0
				hasDigit = false
			}
			continue
		}
		hasDigit = true
		if val < 100000 {
			val = val*10 + int(c-'0')
		}
	}
	if hasDigit {
		applyParam(val)
	}
}
