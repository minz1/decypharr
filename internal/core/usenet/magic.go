package usenet

import "slices"

const (
	sniffBytes   = 512
	mobiAt       = 60
	epubAt       = 30
	ftypAt       = 4
	riffFormatAt = 8
	tsPacketSize = 188
)

type magicPart struct {
	offset int
	bytes  string
}

type signature struct {
	kind   FileKind
	ext    string
	family []string
	parts  []magicPart
}

func (s signature) matches(data []byte) bool {
	for _, part := range s.parts {
		end := part.offset + len(part.bytes)
		if len(data) < end || string(data[part.offset:end]) != part.bytes {
			return false
		}
	}
	return true
}

func container(kind FileKind, magic string) signature {
	return signature{kind: kind, parts: []magicPart{{0, magic}}}
}

func content(ext string, family []string, parts ...magicPart) signature {
	return signature{kind: KindPlain, ext: ext, family: family, parts: parts}
}

func signatures() []signature {
	audio := []string{"m4b", "m4a", "mp4"}
	mpeg := []string{"mpg", "mpeg", "vob", "m2v"}
	return []signature{
		container(KindPAR2, "PAR2\x00PKT"),
		container(KindRAR, "Rar!\x1a\x07\x00"),
		container(KindRAR, "Rar!\x1a\x07\x01\x00"),
		content(extEPUB, []string{extEPUB},
			magicPart{0, "PK\x03\x04"}, magicPart{epubAt, "mimetypeapplication/epub+zip"}),
		container(KindZIP, "PK\x03\x04"),
		container(KindZIP, "PK\x07\x08"),
		container(KindSevenZip, "7z\xbc\xaf\x27\x1c"),
		content("mobi", []string{"mobi", "azw", "azw3", "azw4", "prc"}, magicPart{mobiAt, "BOOKMOBI"}),
		content("azw3", []string{"azw", "azw1", "azw3", "tpz"}, magicPart{0, "TPZ"}),
		content("pdf", []string{"pdf"}, magicPart{0, "%PDF-"}),
		content("m4b", audio, magicPart{ftypAt, "ftypM4B "}),
		content("m4a", audio, magicPart{ftypAt, "ftypM4A "}),
		content("mkv", []string{"mkv", "mka", "mks", "mk3d", "webm"}, magicPart{0, "\x1a\x45\xdf\xa3"}),
		content("mp4", []string{"mp4", "m4v", "m4a", "m4b", "mov", "3gp"}, magicPart{ftypAt, "ftyp"}),
		content("avi", []string{"avi", "divx"}, magicPart{0, "RIFF"}, magicPart{riffFormatAt, "AVI "}),
		content("mpg", mpeg, magicPart{0, "\x00\x00\x01\xba"}),
		content("mpg", mpeg, magicPart{0, "\x00\x00\x01\xb3"}),
		content("ts", []string{"ts", "m2ts", "mts"}, magicPart{0, "\x47"}, magicPart{tsPacketSize, "\x47"}),
	}
}

func sniffMagic(data []byte) (signature, bool) {
	all := signatures()
	at := slices.IndexFunc(all, func(s signature) bool { return s.matches(data) })
	if at < 0 {
		return signature{}, false
	}
	return all[at], true
}

func documentContainer(ext string) bool {
	switch ext {
	case extEPUB, "kepub", "cbz", "cbr", "cb7", "docx", "xlsx", "pptx", "odt", "ods", "odp", "oxps", "xps":
		return true
	}
	return false
}
