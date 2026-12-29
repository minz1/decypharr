package types

import (
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/sirrobot01/decypharr/internal/utils"
)

const (
	driveRootLength = 3
	driveLength     = 2
	nameLimit       = 255
)

func SafeName(raw, id string) string {
	if raw == "" {
		return ""
	}
	return withoutDrive(utils.PathElement(withoutBackslashes(raw), utils.PathElement(withoutBackslashes(id), "_")))
}

func SafeFilePath(raw, id string) string {
	if hasDriveRoot(raw) {
		raw = raw[driveRootLength:]
	}
	printable := strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return '_'
		}
		return r
	}, withoutBackslashes(raw))
	cleaned := strings.TrimPrefix(path.Clean("/"+printable), "/")
	if cleaned == "" {
		cleaned = utils.PathElement("file-"+withoutBackslashes(id), "file")
	}
	segments := strings.Split(cleaned, "/")
	for i := range segments {
		segments[i] = withoutDrive(segments[i])
	}
	return strings.Join(segments, "/")
}

func AssignNames(files []File) {
	shared := make(map[string]int, len(files))
	for i := range files {
		shared[path.Base(files[i].Path)]++
	}
	taken := make(map[string]bool, len(files))
	for i := range files {
		if base := path.Base(files[i].Path); shared[base] == 1 {
			files[i].Name, taken[base] = base, true
		}
	}
	for i := range files {
		base := path.Base(files[i].Path)
		if shared[base] == 1 {
			continue
		}
		name := strings.ReplaceAll(files[i].Path, "/", " - ")
		if len(name) > nameLimit {
			name = base
		}
		files[i].Name = unused(name, taken)
		taken[files[i].Name] = true
	}
}

func unused(name string, taken map[string]bool) string {
	extension := path.Ext(name)
	stem := strings.TrimSuffix(name, extension)
	if len(extension) >= nameLimit {
		extension = ""
		stem = name
	}
	candidate := trimUTF8Bytes(stem, nameLimit-len(extension)) + extension
	for n := 2; taken[candidate]; n++ {
		suffix := fmt.Sprintf(" (%d)", n)
		budget := nameLimit - len(suffix) - len(extension)
		if budget < 0 {
			extension = ""
			budget = max(nameLimit-len(suffix), 0)
		}
		candidate = trimUTF8Bytes(stem, budget) + suffix + extension
	}
	return candidate
}

func trimUTF8Bytes(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	if limit <= 0 {
		return ""
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

func withoutBackslashes(value string) string {
	return strings.ReplaceAll(value, `\`, "_")
}

func withoutDrive(element string) string {
	if !hasDrive(element) {
		return element
	}
	return element[:1] + "_" + element[driveLength:]
}

func hasDrive(value string) bool {
	if len(value) < driveLength || value[1] != ':' {
		return false
	}
	letter := value[0] | ('a' - 'A')
	return letter >= 'a' && letter <= 'z'
}

func hasDriveRoot(value string) bool {
	return len(value) >= driveRootLength && hasDrive(value) && (value[2] == '/' || value[2] == '\\')
}
