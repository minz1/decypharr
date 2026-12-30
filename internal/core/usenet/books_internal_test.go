package usenet

import (
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
)

const (
	epubHead = "PK\x03\x04................zz......\x00\x00mimetypeapplication/epub+zip"
	mobiHead = "title.......................................................BOOKMOBI"
)

func epub() []byte {
	head := []byte(epubHead[:4])
	head = append(head, make([]byte, epubAt-4)...)
	head = append(head, "mimetypeapplication/epub+zip"...)
	return append(head, blob("", 3*testPart)...)
}

func books() map[string][]byte {
	return map[string][]byte{
		"epub": epub(),
		"pdf":  blob("%PDF-1.7\n", 2*testPart+17),
		"mobi": blob(mobiHead, testPart+5),
		"azw3": blob(mobiHead, testPart+9),
		"m4b":  blob("\x00\x00\x00\x20ftypM4B ", 4*testPart),
	}
}

func TestBooksStayPlainFiles(t *testing.T) {
	t.Parallel()
	for ext, data := range books() {
		t.Run(ext, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			s.post("Some Book."+ext, data)
			got := s.run("Author - Title.nzb")
			name := "Author - Title." + ext
			s.expect(got, map[string][]byte{name: data})
			if got.manifest.Files[0].Type != meta.TypeMedia {
				t.Fatalf("type = %q, want media", got.manifest.Files[0].Type)
			}
		})
	}
}

func TestObfuscatedBooksGetTheirExtensionFromContent(t *testing.T) {
	t.Parallel()
	for ext, data := range books() {
		t.Run(ext, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			s.post("Xk2f9QpLm4Zt8Wd", data)
			got := s.run("Title.nzb")
			want := "Title." + ext
			if ext == "azw3" {
				want = "Title.mobi"
			}
			s.expect(got, map[string][]byte{want: data})
		})
	}
}

func TestEPUBMisnamedAsZIPIsNotUnpacked(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	data := epub()
	s.post("book.zip", data)
	s.expect(s.run("Title.nzb"), map[string][]byte{"Title.epub": data})
}

func TestComicArchiveStaysOneFile(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	data := blob("PK\x03\x04", 2*testPart)
	s.post("Issue 1.cbz", data)
	s.expect(s.run("Issue 1.nzb"), map[string][]byte{"Issue 1.cbz": data})
}

func TestSameBaseNamesNeverMerge(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	movie, document := video(3*testPart), blob("%PDF-", testPart/2)
	book, kindle := epub(), blob(mobiHead, testPart+1)
	s.post("Movie.mkv", movie)
	s.post("Movie.pdf", document)
	s.post("Book.epub", book)
	s.post("Book.azw3", kindle)
	s.expect(s.run("Pack.nzb"), map[string][]byte{
		"Movie.mkv": movie, "Movie.pdf": document, "Book.epub": book, "Book.azw3": kindle,
	})
}

func TestTwoPostsOfOneNameStayApart(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	first, second := video(2*testPart), video(testPart+3)
	s.post("Movie.mkv", first)
	s.post("Movie.mkv", second)
	s.expect(s.run("Pack.nzb"), map[string][]byte{"Movie.mkv": first, "Movie (2).mkv": second})
}

func TestSplitPlainPartsJoin(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	data := video(5 * testPart)
	s.post("Movie.mkv.001", data[:2*testPart+100])
	s.post("Movie.mkv.002", data[2*testPart+100:4*testPart])
	s.post("Movie.mkv.003", data[4*testPart:])
	s.expect(s.run("Film.nzb"), map[string][]byte{"Film.mkv": data})
}

func TestSplitPlainWithAGapIsALayoutError(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.mkv.001", video(testPart))
	s.post("Movie.mkv.003", video(testPart))
	contentRejected(t, s.run("Film.nzb"), "a split file is missing a part")
}
