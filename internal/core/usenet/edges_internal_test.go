package usenet

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"math"
	"slices"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/usenet/gate"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

func TestSeparateRARArchivesAreNotMerged(t *testing.T) {
	t.Parallel()
	for name, names := range map[string][]string{
		"two readable names":        {"Alpha.rar", "Beta.rar"},
		"one readable, one garbled": {"Alpha.rar", "Qw8rT2yU9iOp4aSd.rar"},
	} {
		if got := grouped(names...); len(got) != 2 {
			t.Errorf("%s: groups = %v", name, got)
		}
	}
	for name, names := range map[string][]string{
		"garbled names":         {"Qw8rT2yU9iOp.rar", "aSdFgHjKlZxC.rar"},
		"one readable repeated": {"Alpha.rar", "alpha.RAR"},
	} {
		if got := grouped(names...); len(got) != 1 {
			t.Errorf("%s: groups = %v", name, got)
		}
	}
}

func TestObfuscatedStems(t *testing.T) {
	t.Parallel()
	for stem, want := range map[string]bool{
		"Qw8rT2yU9iOp": true, "aSdFgHjKlZxC": true, "abcdefgh1234": true,
		"Qw8rT2yU9iO": false, "movienamehere": false, "Movie.Name.2024": false, "Фильм2024Фильм": false,
	} {
		if got := obfuscated(stem); got != want {
			t.Errorf("obfuscated(%q) = %v, want %v", stem, got, want)
		}
	}
}

func sevenZipHead(offset uint64) []byte {
	const size = 100
	head := make([]byte, sevenZipStartSize)
	copy(head, "7z\xbc\xaf\x27\x1c")
	binary.LittleEndian.PutUint64(head[sevenZipOffsetAt:], offset)
	binary.LittleEndian.PutUint64(head[sevenZipSizeAt:], size)
	binary.LittleEndian.PutUint32(head[sevenZipCRCAt:], crc32.ChecksumIEEE(head[sevenZipOffsetAt:]))
	return head
}

func TestSevenZipClaimsStopAtTheDeclaredLength(t *testing.T) {
	t.Parallel()
	posted := func(order int, name string, size int64, prefix []byte) *postedFile {
		file := &postedFile{order: order, name: name, head: &nntp.YencMetadata{Size: size}, prefix: prefix}
		file.kind = classify(file)
		return file
	}
	for name, row := range map[string]struct {
		head  []byte
		spare []int64
		taken int
	}{
		"exactly filled":   {sevenZipHead(268), []int64{100, 200, 50}, 2},
		"overshooting":     {sevenZipHead(268), []int64{100, 500}, 0},
		"never filled":     {sevenZipHead(268), []int64{100}, 0},
		"a damaged header": {append(sevenZipHead(268)[:31], 9), []int64{300}, 0},
		"a huge length":    {sevenZipHead(math.MaxUint64), []int64{300}, 0},
		"a short header":   {sevenZipHead(268)[:8], []int64{300}, 0},
	} {
		files := []*postedFile{
			posted(0, "Zz9earlier", 300, []byte("junk")),
			posted(1, "a", 100, row.head),
		}
		for i, size := range row.spare {
			files = append(files, posted(i+2, "Zz9later"+string(rune('a'+i)), size, []byte("junk")))
		}
		for _, c := range group(files) {
			if c.kind == KindSevenZip && len(c.files) != 1+row.taken {
				t.Errorf("%s: claimed %d volumes, want %d", name, len(c.files)-1, row.taken)
			}
		}
	}
}

func TestSevenZipWithoutAHeaderClaimsNothing(t *testing.T) {
	t.Parallel()
	volume := &postedFile{order: 0, name: "a.7z", kind: KindSevenZip, prefix: sevenZipHead(268)}
	spare := &postedFile{order: 1, name: "b", head: &nntp.YencMetadata{Size: 400}}
	if got := group([]*postedFile{volume, spare}); len(got) != 2 {
		t.Fatalf("groups = %d", len(got))
	}
}

func TestPostedNames(t *testing.T) {
	t.Parallel()
	for _, row := range []struct{ subject, yenc, want string }{
		{"a.part1.rar", "x.mkv", "a.part1.rar"},
		{"subject.mkv", "yenc.mp4", "yenc.mp4"},
		{"subject.mkv", "garbled", "subject.mkv"},
		{"subject", "garbled", "garbled"},
		{"subject", "", "subject"},
	} {
		if got := postedName(row.subject, row.yenc); got != row.want {
			t.Errorf("postedName(%q, %q) = %q, want %q", row.subject, row.yenc, got, row.want)
		}
	}
	for in, want := range map[string]string{`a\b.mkv`: "b.mkv", `"x.mkv"`: "x.mkv", "": "", "   ": ""} {
		if got := cleanName(in); got != want {
			t.Errorf("cleanName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSegmentsWithoutAnIDAreALayoutError(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.mkv", video(2*testPart)).ids[1] = ""
	contentRejected(t, s.run("Release.nzb"), "a segment has no message ID")
}

func TestAPostWithoutPartSizeUsesItsRange(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	data := video(3 * testPart)
	file := s.post("Movie.mkv", data)
	s.source.change(file.ids, func(e *served) { e.article.Meta.PartSize = 0 })
	s.expect(s.run("Release.nzb"), map[string][]byte{"Release.mkv": data})
}

func TestASinglePartWithoutAFileSizeUsesThePartSize(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	data := video(testPart)
	s.source.change(s.post("Movie.mkv", data).ids, func(e *served) { e.article.Meta.Size = 0 })
	s.expect(s.run("Release.nzb"), map[string][]byte{"Release.mkv": data})
}

func TestAReleaseNameThatAlreadyHasTheExtension(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	data := video(testPart)
	s.post("x.mkv", data)
	s.expect(s.run("Film.MKV.nzb"), map[string][]byte{"Film.MKV": data})
}

func TestDottedReleaseNameWithoutNZBSuffixStaysIntact(t *testing.T) {
	t.Parallel()
	for input, want := range map[string]string{
		"Show.S01E02":            "Show.S01E02.mkv",
		"Author.Synthetic.Novel": "Author.Synthetic.Novel.mkv",
		"Show.S01E02.NZB":        "Show.S01E02.mkv",
	} {
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			data := video(testPart)
			s.post("x.mkv", data)
			s.expect(s.run(input), map[string][]byte{want: data})
		})
	}
}

func TestTheLongestVolumeSizesTheOthers(t *testing.T) {
	t.Parallel()
	files := []member{
		{postedFile: &postedFile{segments: make([]manifest.Segment, 1)}},
		{postedFile: &postedFile{segments: make([]manifest.Segment, 3)}},
		{postedFile: &postedFile{segments: make([]manifest.Segment, 3)}},
	}
	if got := referenceVolume(files); got != 1 {
		t.Fatalf("reference = %d, want 1", got)
	}
}

func TestAPanicAnywhereRejects(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		dir, volume string
		article     int
	}{
		"a volume header": {"rar5-multi", "movie.part01.rar", 0},
		"the last STAT":   {"zip-stored", "movie.zip", -1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			files := s.postSet(load(t, row.dir))
			ids := files[row.volume].ids
			at := (row.article + len(ids)) % len(ids)
			s.source.change(ids[at:at+1], func(e *served) { e.panics = true })
			refused(t, s.run("Release.nzb"), "panicked")
		})
	}
}

type panickingWriter struct{}

func (panickingWriter) Write(meta.Manifest) error { panic("writer") }

func TestAPanickingWriterIsContained(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.mkv", video(testPart))
	pipeline, err := NewPipeline(s.source, panickingWriter{}, Config{})
	if err != nil {
		t.Fatal(err)
	}
	got := pipeline.Run(t.Context(), Request{ID: "x", Filename: "r.nzb", Content: s.document(), Rules: rules()})
	if got.FailureReason != reasonPanic || got.NZBMetaID != "" || got.Retryable {
		t.Fatalf("result = %+v", got)
	}
}

func TestArticlesAreFetchedOnce(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.postSet(load(t, "rar5-multi"))
	s.run("Release.nzb")
	asked := slices.Clone(s.source.asked)
	slices.Sort(asked)
	if len(slices.Compact(asked)) != len(s.source.asked) {
		t.Fatalf("an article was asked for twice: %v", s.source.asked)
	}
}

func TestASessionStopsAtItsContext(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	session := newSession(s.source, 0)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, answer, err := session.fetch(ctx, "x"); err == nil || answer.Kind() != nntp.AnswerFailed {
		t.Fatalf("fetch = %v, %v", answer, err)
	}
	if answer, err := session.stat(ctx, "x"); err == nil || answer.Kind() != nntp.AnswerFailed {
		t.Fatalf("stat = %v, %v", answer, err)
	}
	if len(s.source.asked) != 0 {
		t.Fatalf("asked = %v", s.source.asked)
	}
	session.keep("y", Article{Data: make([]byte, cacheLimit+1)})
	if _, found := session.lookup("y"); found {
		t.Fatal("cached beyond the limit")
	}
}

func TestReaderBounds(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	file := s.post("a.bin", video(2*testPart))
	posted := &postedFile{segments: []manifest.Segment{
		{Number: 1, MessageID: file.ids[0]}, {Number: 2, MessageID: file.ids[1]},
	}}
	segments, ok := fileSegments(posted, partSize{segment: testPart, file: 2 * testPart})
	all := &layout{}
	if !ok || !all.add(segments) {
		t.Fatal("layout")
	}
	base := &articleReader{ctx: t.Context(), session: newSession(s.source, 2), evidence: &evidence{}, layout: all}
	span := spanReader{base: base, spans: []archive.Range{{Offset: testPart - 2, Length: 4}, {Length: 2}}}
	for name, row := range map[string]struct {
		from io.ReaderAt
		off  int64
		size int
		read int
		err  bool
	}{
		"across articles":    {base, testPart - 2, 4, 4, false},
		"to the end":         {base, 2*testPart - 2, 4, 2, true},
		"past the end":       {base, 2 * testPart, 1, 0, true},
		"negative":           {base, -1, 1, 0, true},
		"nothing":            {base, 5 * testPart, 0, 0, false},
		"across spans":       {span, 2, 4, 4, false},
		"span end":           {span, 5, 4, 1, true},
		"span exact":         {span, 0, 4, 4, false},
		"negative span read": {span, -1, 1, 0, true},
	} {
		n, err := row.from.ReadAt(make([]byte, row.size), row.off)
		if n != row.read || (err != nil) != row.err {
			t.Errorf("%s: ReadAt = %d, %v", name, n, err)
		}
	}
	got := make([]byte, 6)
	if _, err := span.ReadAt(got, 0); err != nil {
		t.Fatal(err)
	}
	data := video(2 * testPart)
	if want := append(slices.Clone(data[testPart-2:testPart+2]), data[:2]...); !bytes.Equal(got, want) {
		t.Fatalf("span read %x, want %x", got, want)
	}
}

func TestLayoutSlicesAndSpansStayInRange(t *testing.T) {
	t.Parallel()
	all := &layout{}
	if !all.add([]meta.Segment{{MessageID: "a", Bytes: 10}, {MessageID: "b", Bytes: 10}}) {
		t.Fatal("layout")
	}
	for _, bad := range [][]archive.Range{{{Offset: 15, Length: 6}}, {{Offset: -1, Length: 2}}, {{Length: 0}}, nil} {
		if _, _, ok := all.slice(bad); ok {
			t.Errorf("slice(%v) succeeded", bad)
		}
	}
	got, size, ok := all.slice([]archive.Range{{Offset: 8, Length: 4}, {Offset: 0, Length: 1}})
	want := []meta.Segment{
		{MessageID: "a", Bytes: 2, SegmentDataStart: 8, EndOffset: 1},
		{MessageID: "b", Bytes: 2, StartOffset: 2, EndOffset: 3},
		{MessageID: "a", Bytes: 1, StartOffset: 4, EndOffset: 4},
	}
	if !ok || size != 5 || !slices.Equal(got, want) {
		t.Fatalf("slice = %+v %d %v", got, size, ok)
	}
	if all.add([]meta.Segment{{Bytes: 0}}) || all.add([]meta.Segment{{Bytes: math.MaxInt64}}) {
		t.Error("an impossible segment was added")
	}
	spans := []archive.Range{{Offset: 100, Length: 10}, {Offset: 200, Length: 10}}
	for _, bad := range []archive.Range{{Offset: 15, Length: 6}, {Offset: -1, Length: 1}, {Length: -1}} {
		if _, composed := compose(spans, []archive.Range{bad}); composed {
			t.Errorf("compose(%v) succeeded", bad)
		}
	}
	composed, ok := compose(spans, []archive.Range{{Offset: 8, Length: 4}})
	if !ok || !slices.Equal(composed, []archive.Range{{Offset: 108, Length: 2}, {Offset: 200, Length: 2}}) {
		t.Fatalf("compose = %v %v", composed, ok)
	}
}

func TestPartSizes(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		part  partSize
		count int
		ok    bool
	}{
		"even":                       {partSize{10, 30}, 3, true},
		"a longer last part":         {partSize{10, 45}, 3, true},
		"a far too long last part":   {partSize{10, 46}, 3, false},
		"nothing left for the last":  {partSize{10, 20}, 3, false},
		"parts larger than the file": {partSize{math.MaxInt64, 10}, 3, false},
		"no file size":               {partSize{10, 0}, 3, false},
		"no part size":               {partSize{0, 30}, 3, false},
		"one part without sizes":     {partSize{0, 0}, 1, false},
	} {
		if _, _, ok := row.part.sizes(row.count); ok != row.ok {
			t.Errorf("%s: ok = %v", name, ok)
		}
	}
}

func TestAPanickingBodyReadIsEvidence(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	file := s.post("a.bin", video(testPart))
	s.source.change(file.ids, func(e *served) { e.panics = true })
	all := &layout{}
	if !all.add([]meta.Segment{{MessageID: file.ids[0], Bytes: testPart}}) {
		t.Fatal("layout")
	}
	found := &evidence{}
	base := &articleReader{ctx: t.Context(), session: newSession(s.source, 1), evidence: found, layout: all, label: "a"}
	if _, err := base.ReadAt(make([]byte, 4), 0); err == nil {
		t.Fatal("a panicked read succeeded")
	}
	result, _, failed := found.failure()
	if !failed || result != gate.Fault("the parser panicked on a") {
		t.Fatalf("evidence = %v %q %v", result, result.Reason(), failed)
	}
}

func TestReleaseNameNormalization(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		filename string
		meta     map[string]string
		want     string
	}{
		"unix subdir uppercase nzb": {filename: "dir/Show.NZB", want: "Show"},
		"windows subdir nzb":        {filename: `dir\sub\Show.NZB`, want: "Show"},
		"padded nzb filename":       {filename: "  dir/Show.S01E02.nzb  ", want: "Show.S01E02"},
		"whitespace only default":   {filename: "   \t\n ", want: "release"},
		"whitespace falls back meta": {
			filename: "   ",
			meta:     map[string]string{"title": "  Meta.Show  "},
			want:     "Meta.Show",
		},
		"bare nzb default": {filename: ".nzb", want: "release"},
		"bare nzb in dir meta": {
			filename: "dir/.NZB",
			meta:     map[string]string{"name": "Fallback"},
			want:     "Fallback",
		},
		"dotted release no nzb":   {filename: "Show.S01E02", want: "Show.S01E02"},
		"double extension kept":   {filename: "Show.nzb.gz", want: "Show.nzb.gz"},
		"subdir double extension": {filename: "dir/Show.nzb.gz", want: "Show.nzb.gz"},
		"trailing slash fallback": {filename: "dir/", want: "release"},
		"dot nzb fallback":        {filename: "..nzb", want: "release"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := releaseName(tc.filename, tc.meta); got != tc.want {
				t.Errorf("releaseName(%q, %v) = %q, want %q", tc.filename, tc.meta, got, tc.want)
			}
		})
	}
}
