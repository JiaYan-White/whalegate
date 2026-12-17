package gateway

import (
	"errors"
	"strings"
	"unicode"
)

// keyinput.go normalises secrets the user types or pastes into the console.
//
// A pasted key almost always carries a trailing newline, sometimes a tab or a
// no-break space picked up from a web page. Trimming those edges is helpful,
// but silently trimming *inside* a key is not: the stored value would differ
// from what the client sends, and every request would come back 401 from the
// upstream while the console still reports the platform as configured.
//
// So the edges are trimmed (spaces, tabs, newlines, NBSP, ideographic space,
// BOM), and anything with whitespace, a control character or a non-ASCII rune
// left in the middle is refused with a message that says what to fix.

var (
	errKeyHasSpace = errors.New("key 中间含有空格或换行，请去掉后再保存（两端多余的空白会自动去掉）")
	errKeyNotASCII = errors.New("key 含有中文或全角字符，可能复制错了，请重新复制再保存")
)

// pasteKey trims the edges a paste adds and validates what remains. An empty
// result means the input was blank; callers decide whether that is an error.
func pasteKey(raw string) (string, error) {
	key := strings.TrimFunc(raw, isPasteSpace)
	if key == "" {
		return "", nil
	}
	for _, r := range key {
		switch {
		case r > unicode.MaxASCII:
			return "", errKeyNotASCII
		case unicode.IsSpace(r), unicode.IsControl(r):
			return "", errKeyHasSpace
		}
	}
	return key, nil
}

// pasteSpaceRunes are the invisible spaces besides the Unicode White_Space set
// that a text editor or web form can wrap around a pasted secret.
const pasteSpaceRunes = "\u00a0\u3000\ufeff"

// isPasteSpace reports whether r is whitespace in the paste sense.
func isPasteSpace(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune(pasteSpaceRunes, r)
}
