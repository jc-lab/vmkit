package vm

import (
	"fmt"
	"slices"
	"strings"
)

// Key is a key in the numberings the backends use.
type Key struct {
	QEMU string // QKeyCode
	VK   int    // Windows virtual key code
}

var keys = map[string]Key{
	"ctrl": {"ctrl", 0x11}, "alt": {"alt", 0x12}, "shift": {"shift", 0x10}, "win": {"meta_l", 0x5B},
	"enter": {"ret", 0x0D}, "esc": {"esc", 0x1B}, "tab": {"tab", 0x09}, "space": {"spc", 0x20},
	"backspace": {"backspace", 0x08}, "del": {"delete", 0x2E}, "insert": {"insert", 0x2D},
	"home": {"home", 0x24}, "end": {"end", 0x23}, "pgup": {"pgup", 0x21}, "pgdn": {"pgdn", 0x22},
	"up": {"up", 0x26}, "down": {"down", 0x28}, "left": {"left", 0x25}, "right": {"right", 0x27},
	"-": {"minus", 0xBD}, "=": {"equal", 0xBB}, "[": {"bracket_left", 0xDB}, "]": {"bracket_right", 0xDD},
	";": {"semicolon", 0xBA}, "'": {"apostrophe", 0xDE}, "`": {"grave_accent", 0xC0}, `\`: {"backslash", 0xDC},
	",": {"comma", 0xBC}, ".": {"dot", 0xBE}, "/": {"slash", 0xBF},
}

func init() {
	for c := 'a'; c <= 'z'; c++ {
		keys[string(c)] = Key{string(c), int(c - 'a' + 'A')}
	}
	for c := '0'; c <= '9'; c++ {
		keys[string(c)] = Key{string(c), int(c)}
	}
	for i := 1; i <= 12; i++ {
		keys[fmt.Sprintf("f%d", i)] = Key{fmt.Sprintf("f%d", i), 0x6F + i}
	}
}

// KeyNames lists the names that [Keyboard].PressKeys accepts.
func KeyNames() []string {
	var out []string
	for k := range keys {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// LookupKeys translates key names.
func LookupKeys(names []string) ([]Key, error) {
	var out []Key
	for _, n := range names {
		k, ok := keys[strings.ToLower(n)]
		if !ok {
			return nil, fmt.Errorf("unknown key %q", n)
		}
		out = append(out, k)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no keys")
	}
	return out, nil
}

const (
	shifted   = `~!@#$%^&*()_+{}|:"<>?`
	unshifted = "`1234567890-=[]\\;',./"
)

// TextKeys translates text to key names of a US keyboard.
func TextKeys(text string) ([][]string, error) {
	var out [][]string
	for _, r := range strings.ReplaceAll(text, "\r\n", "\n") {
		s := string(r)
		switch {
		case r == '\n':
			out = append(out, []string{"enter"})
		case r == '\t':
			out = append(out, []string{"tab"})
		case r == ' ':
			out = append(out, []string{"space"})
		case r >= 'A' && r <= 'Z':
			out = append(out, []string{"shift", strings.ToLower(s)})
		case strings.ContainsRune(shifted, r):
			i := strings.IndexRune(shifted, r)
			out = append(out, []string{"shift", unshifted[i : i+1]})
		default:
			if _, ok := keys[s]; !ok {
				return nil, fmt.Errorf("%q cannot be typed on a US keyboard", r)
			}
			out = append(out, []string{s})
		}
	}
	return out, nil
}
