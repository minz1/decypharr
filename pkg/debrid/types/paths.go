package types

import (
	"path"
	"strings"

	"github.com/sirrobot01/decypharr/internal/utils"
)

const driveRootLength = 3

func SafeName(raw, id string) string {
	if raw == "" {
		return ""
	}
	return utils.PathElement(withoutBackslashes(raw), utils.PathElement(withoutBackslashes(id), "_"))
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
	if cleaned := strings.TrimPrefix(path.Clean("/"+printable), "/"); cleaned != "" {
		return cleaned
	}
	return utils.PathElement("file-"+withoutBackslashes(id), "file")
}

func withoutBackslashes(value string) string {
	return strings.ReplaceAll(value, `\`, "_")
}

func hasDriveRoot(value string) bool {
	if len(value) < driveRootLength || value[1] != ':' || (value[2] != '/' && value[2] != '\\') {
		return false
	}
	letter := value[0] | ('a' - 'A')
	return letter >= 'a' && letter <= 'z'
}
