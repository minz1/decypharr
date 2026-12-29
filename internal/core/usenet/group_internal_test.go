package usenet

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func grouped(names ...string) map[string]string {
	files := make([]*postedFile, len(names))
	for i, name := range names {
		files[i] = &postedFile{order: i, name: name}
		files[i].kind = classify(files[i])
	}
	out := map[string]string{}
	for _, c := range group(files) {
		members := make([]string, len(c.files))
		for i, file := range c.files {
			members[i] = file.name
		}
		out[c.kind.String()+" "+strings.Join(members, "+")] = c.fault
	}
	return out
}

func TestGroupingIsPartitionedByKind(t *testing.T) {
	t.Parallel()
	got := grouped(
		"Movie.part02.rar", "Movie.mkv", "Movie.pdf", "Movie.part01.rar", "Movie.7z.002", "Movie.7z.001",
		"Movie.zip", "Movie.z01", "Other.r00", "Other.rar", "Movie.mkv.002", "Movie.mkv.001", "Book.epub",
		"Book.azw3", "Movie.nfo", "Movie.par2", "Movie.sfv",
	)
	want := []string{
		"7z Movie.7z.001+Movie.7z.002",
		"nfo Movie.nfo",
		"nfo Movie.sfv",
		"par2 Movie.par2",
		"plain Book.azw3",
		"plain Book.epub",
		"plain Movie.mkv",
		"plain Movie.mkv.001+Movie.mkv.002",
		"plain Movie.pdf",
		"rar Other.rar+Other.r00",
		"rar Movie.part01.rar+Movie.part02.rar",
		"zip Movie.z01+Movie.zip",
	}
	keys := slices.Sorted(maps.Keys(got))
	slices.Sort(want)
	if !slices.Equal(keys, want) {
		t.Fatalf("groups = %q, want %q", keys, want)
	}
}

func TestLayoutFaults(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		names []string
		fault string
	}{
		"a repeated volume":     {[]string{"a.part1.rar", "a.part01.rar"}, "two posted files claim the same volume"},
		"a split zip, no close": {[]string{"a.z01", "a.z02"}, "the split ZIP has no closing volume"},
		"a split file from 2":   {[]string{"a.mkv.002", "a.mkv.003"}, "a split file is missing a part"},
		"a split file from 0":   {[]string{"a.mkv.000", "a.mkv.001"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := slices.Collect(maps.Values(grouped(row.names...)))
			if len(got) != 1 || got[0] != row.fault {
				t.Fatalf("faults = %q, want %q", got, row.fault)
			}
		})
	}
}

func TestVolumeNames(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]volume{
		"a.rar":         {KindRAR, "a", 0, styleSingle},
		"a.part003.rar": {KindRAR, "a", 3, stylePart},
		"a.party.rar":   {KindRAR, "a.party", 0, styleSingle},
		"a.r00":         {KindRAR, "a", 1, styleOldRAR},
		"a.s05":         {KindRAR, "a", 106, styleOldRAR},
		"a.7z":          {KindSevenZip, "a", 1, styleSingle},
		"a.7z.004":      {KindSevenZip, "a", 4, styleNumbered},
		"a.rar.002":     {KindRAR, "a", 2, styleNumbered},
		"a.zip.002":     {KindZIP, "a", 2, styleNumbered},
		"a.zip":         {KindZIP, "a", closingVolume, styleClosing},
		"a.z02":         {KindZIP, "a", 2, styleSpanned},
		"a.mkv.002":     {KindPlain, "a.mkv", 2, styleNumbered},
		"a.002":         {KindUnknown, "a", 2, styleNumbered},
		"a.2024.002":    {KindUnknown, "a.2024", 2, styleNumbered},
	} {
		if got, ok := parseVolume(name); !ok || got != want {
			t.Errorf("parseVolume(%q) = %+v %v, want %+v", name, got, ok, want)
		}
	}
	for _, name := range []string{"a.mkv", "a", ".rar", "a.z", "a.zab", "a.q01", "a.r1"} {
		if got, ok := parseVolume(name); ok {
			t.Errorf("parseVolume(%q) = %+v, want none", name, got)
		}
	}
}

func TestMagicComesBeforeTheExtension(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		file string
		head string
		want FileKind
	}{
		"rar4":                   {"x.bin", "Rar!\x1a\x07\x00", KindRAR},
		"rar5":                   {"x.mkv", "Rar!\x1a\x07\x01\x00", KindRAR},
		"7z":                     {"x.bin", "7z\xbc\xaf\x27\x1c", KindSevenZip},
		"zip":                    {"x.bin", "PK\x03\x04", KindZIP},
		"split zip":              {"x", "PK\x07\x08", KindZIP},
		"par2":                   {"x.mkv", "PAR2\x00PKT", KindPAR2},
		"pdf named par2":         {"x.par2", "%PDF-", KindPlain},
		"video named rar":        {"x.rar", "\x1a\x45\xdf\xa3", KindRAR},
		"office document":        {"x.docx", "PK\x03\x04", KindPlain},
		"obfuscated mkv":         {"x", "\x1a\x45\xdf\xa3", KindPlain},
		"unknown, no extension":  {"x", "junk", KindUnknown},
		"unknown, number":        {"x.042", "junk", KindUnknown},
		"unknown, any extension": {"x.flac", "junk", KindPlain},
		"later volume":           {"x.part02.rar", "\x1a\x45\xdf\xa3", KindRAR},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			file := &postedFile{name: row.file, prefix: []byte(row.head)}
			if got := classify(file); got != row.want {
				t.Fatalf("classify = %v, want %v", got, row.want)
			}
		})
	}
}

func TestSameBaseArchivesOfTwoFormatsStayApart(t *testing.T) {
	t.Parallel()
	for _, names := range [][]string{
		{"Book.zip.001", "Book.zip.002", "Book.7z.001", "Book.7z.002"},
		{"Book.7z.001", "Book.7z.002", "Book.zip.001", "Book.zip.002"},
	} {
		got := slices.Sorted(maps.Keys(grouped(names...)))
		want := []string{"7z Book.7z.001+Book.7z.002", "zip Book.zip.001+Book.zip.002"}
		if !slices.Equal(got, want) {
			t.Errorf("groups = %q, want %q", got, want)
		}
	}
}

func TestSameBaseNumberedArchivesWithSameSniffedKindStayApart(t *testing.T) {
	t.Parallel()
	names := []string{"Book.zip.001", "Book.zip.002", "Book.7z.001", "Book.7z.002"}
	files := make([]*postedFile, len(names))
	for i, name := range names {
		files[i] = &postedFile{order: i, name: name, prefix: []byte("PK\x03\x04")}
		files[i].kind = classify(files[i])
	}
	got := map[string]string{}
	for _, c := range group(files) {
		members := make([]string, len(c.files))
		for i, file := range c.files {
			members[i] = file.name
		}
		got[c.kind.String()+" "+strings.Join(members, "+")] = c.fault
	}
	keys := slices.Sorted(maps.Keys(got))
	want := []string{"zip Book.7z.001+Book.7z.002", "zip Book.zip.001+Book.zip.002"}
	if !slices.Equal(keys, want) {
		t.Fatalf("groups = %q, want %q", keys, want)
	}
	for label, fault := range got {
		if fault != "" {
			t.Errorf("%s: fault = %q, want none", label, fault)
		}
	}
}
