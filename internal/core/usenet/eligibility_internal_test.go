package usenet

import (
	"encoding/binary"
	"hash/crc32"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/usenet/verdict"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

func rarBlock(body []byte) []byte {
	sized := append(binary.AppendUvarint(nil, uint64(len(body))), body...)
	return append(binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(sized)), sized...)
}

func rarOf(name string, data []byte, closed bool) []byte {
	out := append([]byte("Rar!\x1a\x07\x01\x00"), rarBlock([]byte{1, 0, 0})...)
	file := binary.AppendUvarint([]byte{2, 2}, uint64(len(data)))
	file = binary.AppendUvarint(append(file, 0), uint64(len(data)))
	file = binary.AppendUvarint(append(file, 0x20, 0, 1), uint64(len(name)))
	out = append(append(out, rarBlock(append(file, name...))...), data...)
	if closed {
		out = append(out, rarBlock([]byte{5, 0, 0})...)
	}
	return out
}

func unscreened(tb testing.TB, got ran) {
	tb.Helper()
	refused(tb, got, unscreenedRelease)
	if got.Retryable {
		tb.Fatal("a release that cannot be screened is not retryable")
	}
}

func loseLastArticle(s *site, file *upload) { s.source.drop(file.ids[len(file.ids)-1]) }

func TestATailMissCountsOnlyAfterTheContentsAreScreened(t *testing.T) {
	t.Parallel()
	payload := video(3 * testPart)
	for name, row := range map[string]struct {
		entry  string
		closed bool
		lose   func(s *site, file *upload)
		check  func(tb testing.TB, got ran)
	}{
		"an unwanted entry, tail gone on STAT": {
			"setup.exe", false,
			func(s *site, file *upload) {
				s.source.change(file.ids[len(file.ids)-1:], func(e *served) { e.statGone = true })
			},
			func(tb testing.TB, got ran) { contentRejected(tb, got, verdict.ReasonNothingLeft) },
		},
		"a sample entry, tail gone on STAT": {
			"movie-sample.mkv", false,
			func(s *site, file *upload) {
				s.source.change(file.ids[len(file.ids)-1:], func(e *served) { e.statGone = true })
			},
			func(tb testing.TB, got ran) { contentRejected(tb, got, verdict.ReasonNothingLeft) },
		},
		"an unwanted entry, tail needed by the listing": {"setup.exe", true, loseLastArticle, unscreened},
		"a wanted entry, tail needed by the listing":    {"movie.mkv", true, loseLastArticle, articlesMissing},
		"a wanted entry, tail gone":                     {"movie.mkv", false, loseLastArticle, articlesMissing},
		"a wanted entry, tail gone on STAT": {
			"movie.mkv", false,
			func(s *site, file *upload) {
				s.source.change(file.ids[len(file.ids)-1:], func(e *served) { e.statGone = true })
			},
			articlesMissing,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			row.lose(s, s.post("release.rar", rarOf(row.entry, payload, row.closed)))
			row.check(t, s.run("Release.nzb"))
		})
	}
}

func TestATailMissBesideALockedOrSplitArchive(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		dir, tail string
		check     func(tb testing.TB, got ran)
	}{
		"a locked RAR": {
			"rar5-aes", "movie.part09.rar",
			func(tb testing.TB, got ran) { contentRejected(tb, got, lockedRelease) },
		},
		"a split ZIP": {"zip-split", "movie.zip", unscreened},
		"a ZIP":       {"zip-stored", "movie.zip", unscreened},
		"a 7z":        {"7z-multi", "movie.7z.009", unscreened},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			loseLastArticle(s, s.postSet(load(t, row.dir))[row.tail])
			row.check(t, s.run("Release.nzb"))
		})
	}
}

func TestASampleArchiveIsNeverReinstated(t *testing.T) {
	t.Parallel()
	for name, lost := range map[string]bool{"missing": true, "present": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			file := s.post("movie-sample.part01.rar", rarOf("movie.mkv", video(testPart), true))
			if lost {
				s.source.drop(file.ids...)
			}
			contentRejected(t, s.run("Release.nzb"), verdict.ReasonNothingLeft)
		})
	}
}

func TestAnUnidentifiedDeadPostNeverCondemnsARelease(t *testing.T) {
	t.Parallel()
	for name, data := range map[string][]byte{
		"an obfuscated PAR2":  blob("PAR2\x00PKT", testPart),
		"an obfuscated video": video(3 * testPart),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			s.source.drop(s.post("Zk3j9QmP2xLa7", data).ids...)
			got := s.run("Release.nzb")
			contentRejected(t, got, verdict.ReasonNothingLeft)
		})
	}
}

func TestMalformedNumberingAnywhereBlocksAMissingVerdict(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		broken  string
		numbers []int
		reason  string
		check   func(tb testing.TB, got ran, reason string)
	}{
		"an omitted first number":  {"", []int{0, 1}, "do not start at the beginning", contentRejected},
		"a broken sibling":         {"Show.E01.mkv", []int{1, 1, 3}, "numbers its segments ambiguously", contentRejected},
		"a broken filtered sample": {"Show.sample.mkv", []int{1, 1, 3}, verdict.ReasonMalformed, refused},
		"a broken filtered par2":   {"Show.par2", []int{2, 3, 4}, verdict.ReasonMalformed, refused},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			lost := s.post("Show.E02.mkv", video(2*testPart))
			s.source.drop(lost.ids...)
			if row.broken == "" {
				lost.numbers = row.numbers
			} else {
				s.post(row.broken, video(3*testPart)).numbers = row.numbers
			}
			got := s.run("Show.nzb")
			row.check(t, got, row.reason)
			if got.Retryable {
				t.Fatal("a malformed NZB is not retryable")
			}
		})
	}
}

func TestAnArchiveMissingItsLastVolumeIsScreenedFromTheRest(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		dir, last, password string
		arrange             func(s *site, files map[string]*upload)
		check               func(tb testing.TB, got ran)
	}{
		"with the password": {"rar5-hp", "movie.part09.rar", "secret", nil, articlesMissing},
		"without the password": {
			"rar5-hp", "movie.part09.rar", "", nil,
			func(tb testing.TB, got ran) { contentRejected(tb, got, lockedRelease) },
		},
		"an article with no answer": {
			"rar5-multi", "movie.part17.rar", "",
			func(s *site, files map[string]*upload) {
				s.source.change(files["movie.part02.rar"].ids, func(e *served) {
					e.answer, e.err = nntp.Failed(), errArticle
				})
			},
			func(tb testing.TB, got ran) {
				refused(tb, got, verdict.ReasonIncomplete)
				if !got.Retryable {
					tb.Fatal("want a retry")
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			files := s.postSet(load(t, row.dir))
			s.source.drop(files[row.last].ids...)
			if row.arrange != nil {
				row.arrange(s, files)
			}
			row.check(t, s.run("Release.nzb", func(r *Request, _ *Config) { r.Password = row.password }))
		})
	}
}

func TestACorruptUnidentifiedPostRejectsTheRelease(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	file := s.post("Zk3j9QmP2xLa7", video(testPart))
	s.source.change(file.ids, func(e *served) { e.answer, e.err = answertest.Corrupt(t), errArticle })
	contentRejected(t, s.run("Release.nzb"), "corrupt article")
}

func TestAnInnerZIPIsNotTakenForATruncatedOuterOne(t *testing.T) {
	t.Parallel()
	inner := zipOf(t, zipped{name: "movie.mkv", data: video(testPart / 2)})
	s := newSite(t)
	outer := zipOf(t, zipped{name: "inner.zip", data: inner}, zipped{name: "setup.exe", data: video(testPart)})
	loseLastArticle(s, s.post("release.zip", outer))
	unscreened(t, s.run("Release.nzb"))
}

func TestAnUnseenVolumeMayHoldTheWantedEntry(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("movie.part1.rar", rarOf("setup.exe", video(testPart), true))
	s.source.drop(s.post("movie.part2.rar", rarOf("movie.mkv", video(testPart), true)).ids...)
	unscreened(t, s.run("Release.nzb"))
}

func TestAShorterFirstVolumeIsStillRead(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.source.drop(s.post("movie.7z.001", blob("7z\xbc\xaf\x27\x1c", testPart)).ids...)
	s.post("movie.7z.002", video(2*testPart))
	s.post("movie.7z.003", video(testPart))
	articlesMissing(t, s.run("Release.nzb"))
}

func TestADamagedFileIsRejectedDespiteAMissingSibling(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		damage func(e *served)
		reason string
	}{
		"corrupt":   {func(e *served) { e.answer, e.err = answertest.Corrupt(t), errArticle }, "corrupt article"},
		"misplaced": {func(e *served) { e.article.Data = e.article.Data[1:] }, "do not fit the NZB layout"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			first := s.post("movie.mkv.001", video(testPart))
			s.source.change(first.ids, row.damage)
			s.source.drop(s.post("movie.mkv.002", video(testPart)).ids...)
			contentRejected(t, s.run("Release.nzb"), row.reason)
		})
	}
}

func TestAReadablePostNothingRecognisesIsLeftOut(t *testing.T) {
	t.Parallel()
	data := video(testPart)
	for name, row := range map[string]struct {
		post string
		drop bool
	}{
		"readable":            {"Zk3j9QmP2xLa7", false},
		"named like a sample": {"Movie-sample", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			s.post("Movie.mkv", data)
			other := s.post(row.post, blob("junk", testPart))
			if row.drop {
				s.source.drop(other.ids...)
			}
			s.expect(s.run("Release.nzb"), map[string][]byte{"Release.mkv": data})
		})
	}
}

func TestASampleSetIsNeverAdmitted(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct{ base, volume string }{
		"by one of its volumes": {"movie", "movie-sample.rar"},
		"by its own name":       {"moviesample.mkv", "moviesample.mkv.rar"},
	} {
		set := &candidate{
			kind:  KindRAR,
			base:  row.base,
			files: []member{{postedFile: &postedFile{name: row.volume}}},
		}
		if admits(set, rules()) {
			t.Errorf("a sample set was admitted %s", name)
		}
	}
}

func TestAnInnerArchiveIsNotContentOfATruncatedOne(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	loseLastArticle(s, s.post("release.rar", rarOf("inner.zip", video(2*testPart), true)))
	unscreened(t, s.run("Release.nzb", func(r *Request, _ *Config) {
		r.Rules.Allowed = append(r.Rules.Allowed, "zip")
	}))
}
