package clipboard

import "unicode/utf16"

// windowsUnits encodes text as the NUL-terminated UTF-16 that Windows'
// CF_UNICODETEXT format holds. Line breaks become CRLF, the native form
// older Windows programs expect; an existing CRLF is kept as is. The text has
// already been validated, so it contains no NUL and no invalid UTF-8.
func windowsUnits(text string) []uint16 {
	units := make([]uint16, 0, len(text)+1)
	var prev rune
	for _, r := range text {
		if r == '\n' && prev != '\r' {
			units = append(units, '\r')
		}
		units = utf16.AppendRune(units, r)
		prev = r
	}
	return append(units, 0)
}
