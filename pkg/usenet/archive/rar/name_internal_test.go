package rar

import (
	"testing"
)

func TestUnicodeName(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		field []byte
		want  string
	}{
		"utf-8 without encoding": {[]byte("Café.mkv"), "Café.mkv"},
		"wide": {
			append([]byte("Caf?.mkv\x00"),
				0x00, 0xAA, 'C', 0, 'a', 0, 'f', 0, 0xE9, 0x00,
				0xAA, '.', 0, 'm', 0, 'k', 0, 'v', 0),
			"Café.mkv",
		},
		"high byte and copy run": {
			append([]byte("??.mkv\x00"), 0x04, 0x5C, 0x1F, 0x40, 0x02),
			"Пр.mkv",
		},
		"truncated encoding keeps the decoded prefix": {
			append([]byte("Caf?.mkv\x00"), 0x00, 0xAA, 'C', 0, 'a'),
			"C",
		},
		"empty encoding falls back to the OEM name": {[]byte("movie.mkv\x00"), "movie.mkv"},
	}
	for name, tt := range tests {
		if got := unicodeName(tt.field); got != tt.want {
			t.Errorf("%s: unicodeName = %q, want %q", name, got, tt.want)
		}
	}
}
