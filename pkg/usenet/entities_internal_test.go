package usenet

import "testing"

func TestDecodeEntities(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"a@b":                   "a@b",
		"a&b@c":                 "a&b@c",
		"a&b;c@d":               "a&b;c@d",
		"a&amp;b@c":             "a&b@c",
		"a&&amp;b@c":            "a&&b@c",
		"a&amp;amp;b@c":         "a&amp;b@c",
		"a&amp;lt;b@c":          "a&lt;b@c",
		"&lt;a@b&gt;":           "<a@b>",
		"a&quot;&apos;b@c":      `a"'b@c`,
		"a&#36;&#x24;b@c":       "a$$b@c",
		"a&#0;&#x110000;&#;b@c": "a&#0;&#x110000;&#;b@c",
	} {
		if got := decodeEntities(in); got != want {
			t.Errorf("decodeEntities(%q) = %q, want %q", in, got, want)
		}
	}
}
