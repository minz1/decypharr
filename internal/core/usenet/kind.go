package usenet

import (
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

type FileKind uint8

const (
	KindUnknown FileKind = iota
	KindPlain
	KindRAR
	KindSevenZip
	KindZIP
	KindPAR2
	KindNFO
)

func (k FileKind) String() string {
	switch k {
	case KindUnknown:
		return "unknown"
	case KindPlain:
		return "plain"
	case KindRAR:
		return extRAR
	case KindSevenZip:
		return extSevenZip
	case KindZIP:
		return extZIP
	case KindPAR2:
		return "par2"
	case KindNFO:
		return "nfo"
	}
	return "invalid"
}

func (k FileKind) archive() bool { return k == KindRAR || k == KindSevenZip || k == KindZIP }

type volumeStyle uint8

const (
	styleSingle volumeStyle = iota + 1
	stylePart
	styleOldRAR
	styleNumbered
	styleSpanned
	styleClosing
)

type volume struct {
	kind  FileKind
	stem  string
	order int
	style volumeStyle
}

func (v volume) continuation() bool {
	switch v.style {
	case stylePart, styleNumbered:
		return v.order > 1
	case styleOldRAR, styleSpanned:
		return true
	case styleSingle, styleClosing:
	}
	return false
}

const (
	extEPUB     = "epub"
	extRAR      = "rar"
	extSevenZip = "7z"
	extZIP      = "zip"

	numberedDigits  = 3
	minVolumeDigits = 2
	volumesPerRune  = 100
	closingVolume   = math.MaxInt32
)

func parseVolume(name string) (volume, bool) {
	suffix := filepath.Ext(name)
	stem := strings.TrimSuffix(name, suffix)
	ext := strings.ToLower(strings.TrimPrefix(suffix, "."))
	switch {
	case stem == "" || ext == "":
		return volume{}, false
	case len(ext) == numberedDigits && digits(ext):
		return numberedVolume(stem, number(ext)), true
	case ext == extRAR:
		return rarVolume(stem), true
	case ext == extSevenZip:
		return volume{KindSevenZip, stem, 1, styleSingle}, true
	case ext == extZIP:
		return volume{KindZIP, stem, closingVolume, styleClosing}, true
	case len(ext) <= minVolumeDigits || !digits(ext[1:]):
		return volume{}, false
	case ext[0] == 'z':
		return volume{KindZIP, stem, number(ext[1:]), styleSpanned}, true
	case ext[0] >= 'r' && ext[0] <= 'y':
		return volume{KindRAR, stem, int(ext[0]-'r')*volumesPerRune + number(ext[1:]) + 1, styleOldRAR}, true
	}
	return volume{}, false
}

func numberedVolume(stem string, order int) volume {
	inner := extension(stem)
	outer := strings.TrimSuffix(stem, filepath.Ext(stem))
	switch inner {
	case extRAR:
		return volume{KindRAR, outer, order, styleNumbered}
	case extSevenZip:
		return volume{KindSevenZip, outer, order, styleNumbered}
	case extZIP:
		return volume{KindZIP, outer, order, styleNumbered}
	}
	if strings.ContainsFunc(inner, unicode.IsLetter) {
		return volume{KindPlain, stem, order, styleNumbered}
	}
	return volume{KindUnknown, stem, order, styleNumbered}
}

func rarVolume(stem string) volume {
	if part, found := strings.CutPrefix(extension(stem), "part"); found && digits(part) {
		return volume{KindRAR, strings.TrimSuffix(stem, filepath.Ext(stem)), number(part), stylePart}
	}
	return volume{KindRAR, stem, 0, styleSingle}
}

func extension(name string) string {
	return strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
}

func digits(text string) bool { return text != "" && strings.Trim(text, "0123456789") == "" }

func number(text string) int {
	n, err := strconv.Atoi(text)
	if err != nil {
		return closingVolume
	}
	return n
}
