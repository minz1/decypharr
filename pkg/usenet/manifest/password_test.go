package manifest_test

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

func TestSplitPassword(t *testing.T) {
	t.Parallel()
	for in, want := range map[string][2]string{
		"Release.nzb":             {"Release.nzb", ""},
		"Release{{secret}}.nzb":   {"Release.nzb", "secret"},
		"Release {{secret}}.nzb":  {"Release.nzb", "secret"},
		"Release{{secret}}":       {"Release", "secret"},
		"Release{{a{b}c}}.nzb":    {"Release.nzb", "a{b}c"},
		"Release{{ two words }}":  {"Release", " two words "},
		"Release{{ }}":            {"Release", " "},
		"Release{{}}.nzb":         {"Release{{}}.nzb", ""},
		"Release{{open.nzb":       {"Release{{open.nzb", ""},
		"Release}}x{{.nzb":        {"Release}}x{{.nzb", ""},
		"Release{{p&<\"'é>}}.nzb": {"Release.nzb", "p&<\"'é>"},
	} {
		if name, password := manifest.SplitPassword(in); name != want[0] || password != want[1] {
			t.Errorf("SplitPassword(%q) = %q, %q, want %q, %q", in, name, password, want[0], want[1])
		}
	}
}

func TestDecodeCollectsEveryPassword(t *testing.T) {
	t.Parallel()
	got := mustDecode(t, nzbOf(
		`<head><meta type="password">a&amp;b</meta><meta type="title">t</meta>`+
			`<meta type="Password"> c </meta><meta type="password">a&#38;b</meta><meta type="password"></meta>`+
			`<meta type="password">&#32;c&#32;</meta><meta type="password">c</meta>`+
			`<meta type="password">&#32;</meta><meta type="password">`+"\n    laid out\n  "+`</meta></head>`,
		fileOf(1, "f", segOf(1, "a@x")),
	))
	if want := []string{"a&b", " c ", "c", " ", "laid out"}; !reflect.DeepEqual(got.Passwords, want) {
		t.Fatalf("passwords = %q, want %q", got.Passwords, want)
	}
}

func TestWithPasswords(t *testing.T) {
	t.Parallel()
	const file = `<file poster="p" date="1" subject="&quot;f&quot;"><groups/><segments>` +
		`<segment bytes="1" number="1">a@x</segment></segments></file></nzb>`
	const own = `<head><meta type="title">t</meta><meta type="password">own</meta></head>`
	for name, content := range map[string]string{
		"plain":      `<nzb>` + own + file,
		"namespaced": `<?xml version="1.0"?><!DOCTYPE nzb><!-- <nzb> --><nzb xmlns="http://x/nzb">` + own + file,
		"latin-1":    `<?xml version="1.0" encoding="iso-8859-1"?>` + "\n<nzb>" + own + file,
	} {
		marked, ok := manifest.WithPasswords([]byte(content), " p&<\"'é>\u4e16\n", "in name ")
		if !ok {
			t.Fatalf("%s: the password was not stored", name)
		}
		got := mustDecode(t, string(marked))
		if want := []string{" p&<\"'é>\u4e16\n", "own", "in name "}; !reflect.DeepEqual(got.Passwords, want) {
			t.Errorf("%s: passwords = %q, want %q", name, got.Passwords, want)
		}
		if got.Metadata["title"] != "t" || len(got.Files) != 1 {
			t.Errorf("%s: metadata %v, %d files, want the rest unchanged", name, got.Metadata, len(got.Files))
		}
	}
	for name, content := range map[string]string{
		"not XML": "garbage", "empty": "", "closed root": "<nzb/>", "a second root": "<nzb></nzb><nzb>",
		"other root": `<html></html>`,
	} {
		if marked, ok := manifest.WithPasswords([]byte(content), "p", ""); ok || string(marked) != content {
			t.Errorf("%s: content = %q, %v, want it unchanged", name, marked, ok)
		}
	}
	large := []byte(strings.Replace(generatedNZB(4, 8), "<head>", "<head>\n", 1))
	if marked, ok := manifest.WithPasswords(large, "p", ""); !ok || bytes.Equal(marked, large) {
		t.Error("a generated NZB did not take the password")
	}
}
