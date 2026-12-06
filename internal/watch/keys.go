package watch

import (
	"bytes"
	"strconv"
	"strings"
	"unicode/utf8"
)

// KeyKind is what a key press or mouse event is.
type KeyKind int

const (
	KeyRune KeyKind = iota + 1
	KeyUp
	KeyDown
	KeyLeft
	KeyRight
	KeyPageUp
	KeyPageDown
	KeyHome
	KeyEnd
	KeyEnter
	KeyEsc
	KeyBackspace
	KeyCtrlC
	KeyMouse
)

// Key is one input event.
type Key struct {
	Kind  KeyKind
	Rune  rune  // for KeyRune
	Mouse Mouse // for KeyMouse
}

// Mouse is a mouse event in SGR encoding. Button 0 is the left button, 64
// and 65 are the wheel up and down. X and Y count from 1.
type Mouse struct {
	Button int
	X, Y   int
	Press  bool
}

// The mouse buttons vidan watch reads.
const (
	ButtonLeft      = 0
	ButtonWheelUp   = 64
	ButtonWheelDown = 65
)

// Bracketed paste: what is pasted arrives between these, and is dropped, so
// that pasted text is never read as keys (d clears a notification for good).
const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

// maxTail bounds the incomplete sequence a Parser keeps for the next read.
const maxTail = 64

// Parser reads input events from a terminal in raw mode, one read at a time.
// It keeps an escape sequence that a read cut off for the next read, and
// drops pasted text.
type Parser struct {
	tail    []byte
	pasting bool
}

// ParseKeys reads the input events in one buffer, with a new Parser.
func ParseKeys(buf []byte) []Key {
	var p Parser
	return p.Feed(buf)
}

// Feed returns the input events in buf, the next read. A lone ESC at the end
// of a read is the Esc key: terminals send a whole escape sequence in one
// write.
func (p *Parser) Feed(in []byte) []Key {
	buf := append(p.tail, in...)
	p.tail = nil
	var keys []Key
	for i := 0; i < len(buf); {
		if p.pasting {
			end := bytes.Index(buf[i:], []byte(pasteEnd))
			if end < 0 {
				// Keep what could be the start of the end marker.
				p.tail = append([]byte(nil), buf[max(i, len(buf)-len(pasteEnd)+1):]...)
				return keys
			}
			i += end + len(pasteEnd)
			p.pasting = false
			continue
		}
		b := buf[i]
		switch {
		case bytes.HasPrefix(buf[i:], []byte(pasteStart)):
			p.pasting = true
			i += len(pasteStart)
		case b == 0x1b:
			k, n := parseEscape(buf[i:])
			if n == 0 {
				if len(buf)-i <= maxTail {
					p.tail = append([]byte(nil), buf[i:]...) // completed by the next read
				}
				return keys
			}
			if k.Kind != 0 {
				keys = append(keys, k)
			}
			i += n
		case b == 0x03:
			keys = append(keys, Key{Kind: KeyCtrlC})
			i++
		case b == '\r' || b == '\n':
			keys = append(keys, Key{Kind: KeyEnter})
			i++
		case b == 0x7f || b == 0x08:
			keys = append(keys, Key{Kind: KeyBackspace})
			i++
		case b < 0x20:
			i++ // other control keys mean nothing here
		default:
			r, n := utf8.DecodeRune(buf[i:])
			if r != utf8.RuneError || n > 1 {
				keys = append(keys, Key{Kind: KeyRune, Rune: r})
			}
			i += n
		}
	}
	return keys
}

// parseEscape parses the escape sequence at the start of b (b[0] is ESC) and
// returns its key, which is zero for a sequence that means nothing here, and
// its length, which is 0 for an incomplete sequence.
func parseEscape(b []byte) (Key, int) {
	if len(b) == 1 {
		return Key{Kind: KeyEsc}, 1
	}
	switch b[1] {
	case '[':
		return parseCSI(b)
	case 'O': // SS3: arrows and Home/End in application cursor mode
		if len(b) < 3 {
			return Key{}, 0
		}
		return Key{Kind: finalKey(b[2], "")}, 3
	case 0x1b:
		return Key{Kind: KeyEsc}, 1 // two Esc presses
	}
	// Alt with a key: the key alone.
	return Key{}, 1
}

func parseCSI(b []byte) (Key, int) {
	if len(b) >= 3 && b[2] == '<' {
		return parseSGRMouse(b)
	}
	// Parameters and intermediates, then a final byte in 0x40..0x7e.
	for i := 2; i < len(b); i++ {
		c := b[i]
		if c >= 0x40 && c <= 0x7e {
			return Key{Kind: finalKey(c, string(b[2:i]))}, i + 1
		}
		if c < 0x20 || c > 0x3f {
			return Key{}, i // not a CSI sequence after all
		}
	}
	return Key{}, 0
}

// finalKey maps a CSI or SS3 sequence to a key kind, 0 for one vidan watch
// does not use.
func finalKey(final byte, params string) KeyKind {
	switch final {
	case 'A':
		return KeyUp
	case 'B':
		return KeyDown
	case 'C':
		return KeyRight
	case 'D':
		return KeyLeft
	case 'H':
		return KeyHome
	case 'F':
		return KeyEnd
	case '~':
		first, _, _ := strings.Cut(params, ";")
		switch first {
		case "1", "7":
			return KeyHome
		case "4", "8":
			return KeyEnd
		case "5":
			return KeyPageUp
		case "6":
			return KeyPageDown
		}
	}
	return 0
}

// parseSGRMouse parses ESC [ < button ; x ; y (M press | m release).
func parseSGRMouse(b []byte) (Key, int) {
	for i := 3; i < len(b); i++ {
		c := b[i]
		if c == 'M' || c == 'm' {
			parts := strings.Split(string(b[3:i]), ";")
			if len(parts) != 3 {
				return Key{}, i + 1
			}
			var v [3]int
			for j, p := range parts {
				n, err := strconv.Atoi(p)
				if err != nil {
					return Key{}, i + 1
				}
				v[j] = n
			}
			return Key{Kind: KeyMouse, Mouse: Mouse{Button: v[0], X: v[1], Y: v[2], Press: c == 'M'}}, i + 1
		}
		if (c < '0' || c > '9') && c != ';' {
			return Key{}, i
		}
	}
	return Key{}, 0
}
