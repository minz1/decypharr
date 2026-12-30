package utils_test

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/utils"
)

func TestMaskIdentity(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		in   string
		want string
	}{
		"empty":         {"", ""},
		"short user":    {"kim", "***"},
		"medium user":   {"alice9", "a***9"},
		"long user":     {"1234567890", "12***90"},
		"short email":   {"ab@example.com", "***@example.com"},
		"regular email": {"operator@example.com", "o***r@example.com"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := utils.MaskIdentity(tc.in); got != tc.want {
				t.Errorf("MaskIdentity(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
