package manifest

import (
	"bytes"
	"encoding/xml"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
)

const passwordType = "password"

func SplitPassword(name string) (string, string) {
	start, end := strings.Index(name, "{{"), strings.LastIndex(name, "}}")
	if start < 0 || end < start+len("{{") {
		return name, ""
	}
	password := strings.TrimSpace(name[start+len("{{") : end])
	if password == "" {
		return name, ""
	}
	return strings.TrimSpace(name[:start]) + strings.TrimSpace(name[end+len("}}"):]), password
}

func Passwords(sources ...string) []string {
	var passwords []string
	for _, source := range sources {
		source = strings.TrimSpace(source)
		if source != "" && !slices.Contains(passwords, source) {
			passwords = append(passwords, source)
		}
	}
	return passwords
}

func WithPasswords(content []byte, passwords ...string) ([]byte, bool) {
	passwords = Passwords(passwords...)
	at := rootEnd(content)
	if at <= 0 || at > len(content) {
		return content, false
	}
	var head bytes.Buffer
	head.WriteString("<head>")
	for _, password := range passwords {
		head.WriteString(`<meta type="` + passwordType + `">` + asciiText(password) + `</meta>`)
	}
	head.WriteString("</head>")
	marked := slices.Concat(content[:at], head.Bytes(), content[at:])
	before, err := Decode(bytes.NewReader(content))
	if err != nil {
		return content, false
	}
	after, err := Decode(bytes.NewReader(marked))
	if err != nil || len(after.Files) != len(before.Files) ||
		!slices.Equal(after.Passwords, Passwords(slices.Concat(passwords, before.Passwords)...)) {
		return content, false
	}
	return marked, true
}

func rootEnd(content []byte) int {
	decoder := xml.NewDecoder(bytes.NewReader(content))
	decoder.CharsetReader = charset.NewReaderLabel
	decoder.Strict = false
	for {
		token, err := decoder.RawToken()
		if err != nil {
			return -1
		}
		if _, ok := token.(xml.StartElement); ok {
			return int(decoder.InputOffset())
		}
	}
}

func asciiText(text string) string {
	var out strings.Builder
	for _, r := range text {
		if r >= utf8.RuneSelf || r < ' ' || strings.ContainsRune(`&<>"'`, r) {
			out.WriteString("&#" + strconv.Itoa(int(r)) + ";")
			continue
		}
		out.WriteRune(r)
	}
	return out.String()
}
