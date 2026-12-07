package clipboard

import (
	"slices"
	"testing"
	"unicode/utf16"
)

func TestWindowsUnits(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     []uint16
	}{
		{"plain", "ab", []uint16{'a', 'b', 0}},
		{"LF becomes CRLF", "a\nb", []uint16{'a', '\r', '\n', 'b', 0}},
		{"CRLF kept", "a\r\nb", []uint16{'a', '\r', '\n', 'b', 0}},
		{"blank lines", "\n\n", []uint16{'\r', '\n', '\r', '\n', 0}},
		{"lone CR kept", "a\rb", []uint16{'a', '\r', 'b', 0}},
		{"BMP unicode", "é日", []uint16{0xE9, 0x65E5, 0}},
		{"astral becomes a surrogate pair", "😀\n", append(utf16.Encode([]rune("😀")), '\r', '\n', 0)},
	} {
		if got := windowsUnits(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("%s: windowsUnits(%q) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}
