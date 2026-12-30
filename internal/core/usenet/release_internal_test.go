package usenet

import (
	"errors"
	"slices"
	"testing"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
)

func TestBrokenNumberingIsNeverMissing(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		numbers []int
		reason  string
	}{
		"1, 1, 3":     {[]int{1, 1, 3}, "numbers its segments ambiguously"},
		"starts at 2": {[]int{2, 3, 4}, "do not start at the beginning"},
		"a hole":      {[]int{1, 2, 4}, "not contiguous"},
	} {
		for _, lost := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := newSite(t)
				file := s.post("Movie.mkv", video(3*testPart))
				file.numbers = row.numbers
				if lost {
					s.source.drop(file.ids...)
				}
				got := s.run("Release.nzb")
				contentRejected(t, got, row.reason)
			})
		}
	}
}

func TestNumberingFromZeroIsRefused(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.mkv", video(3*testPart)).numbers = []int{0, 1, 2}
	contentRejected(t, s.run("Release.nzb"), "do not start at the beginning")
}

func TestFilteredFilesAreNeverProbed(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	movie := video(3 * testPart)
	s.post("Movie.mkv", movie)
	unwanted := []*upload{
		s.post("Movie.sample.mkv", video(testPart)),
		s.post("Movie.par2", blob("PAR2\x00PKT", testPart)),
		s.post("Movie.vol00+01.PAR2", blob("PAR2\x00PKT", testPart)),
		s.post("Movie.nfo", blob("notes", testPart)),
		s.post("movie-sample.part01.rar", blob("Rar!", 2*testPart)),
	}
	var ids []string
	for _, file := range unwanted {
		s.source.drop(file.ids...)
		ids = append(ids, file.ids...)
	}
	got := s.run("Release.nzb")
	s.expect(got, map[string][]byte{"Release.mkv": movie})
	if s.source.wasAsked(ids) {
		t.Fatalf("a filtered file was asked for: %v", s.source.asked)
	}
}

func TestAFilteredMissingFileIsContentRejected(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		file  string
		rules func(r *Rules)
	}{
		"denied extension":  {"setup.exe", func(*Rules) {}},
		"explicitly denied": {"Movie.mkv", func(r *Rules) { r.Denied = []string{"mkv"} }},
		"too small":         {"Movie.mkv", func(r *Rules) { r.MinSize = 1 << 30 }},
		"too large":         {"Movie.mkv", func(r *Rules) { r.MaxSize = 10 }},
		"sample":            {"movie-sample.mkv", func(*Rules) {}},
		"par2":              {"movie.par2", func(*Rules) {}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			s.source.drop(s.post(row.file, video(2*testPart)).ids...)
			got := s.run("Release.nzb", func(r *Request, _ *Config) { row.rules(&r.Rules) })
			contentRejected(t, got, "no eligible release files")
		})
	}
}

func TestSamplesAreKeptWhenAllowed(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	data := video(testPart)
	s.post("Movie.sample.mkv", data)
	got := s.run("Release.nzb", func(r *Request, _ *Config) { r.Rules.AllowSamples = true })
	s.expect(got, map[string][]byte{"Release.mkv": data})
}

func TestASoleNameThatIsRefusedPublishesNothing(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.mkv", video(testPart))
	contentRejected(t, s.run("Free Sample.nzb"), "no eligible release files")
}

func TestASurvivingFileWithNoArticlesIsMissing(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.source.drop(s.post("Movie.mkv", video(3*testPart)).ids...)
	articlesMissing(t, s.run("Release.nzb"))
}

func TestAnUnidentifiedDeadFileDoesNotCondemnARelease(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	movie := video(2 * testPart)
	s.post("Movie.mkv", movie)
	s.source.drop(s.post("Zk3j9QmP2xLa7", video(testPart)).ids...)
	s.expect(s.run("Release.nzb"), map[string][]byte{"Release.mkv": movie})
}

func TestADeadFileBesideFilteredContentIsNotTheContent(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("setup.exe", blob("MZ", testPart))
	s.source.drop(s.post("Zk3j9QmP2xLa7", video(testPart)).ids...)
	contentRejected(t, s.run("Release.nzb"), "no eligible release files")
}

func TestOneMissingFileCondemnsThePack(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Show.E01.mkv", video(2*testPart))
	s.source.drop(s.post("Show.E02.mkv", video(2*testPart+1)).ids...)
	articlesMissing(t, s.run("Show.nzb"))
}

func TestDoubtfulNamesAreNotCalledMissing(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.mkv", video(2*testPart))
	s.source.drop(s.post("Movie.mkv", video(testPart)).ids...)
	refused(t, s.run("Release.nzb"), "articles are missing but two posted files share the name")
}

func TestUncertainAnswersGiveNoVerdict(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		answer    func(tb testing.TB) nntp.Answer
		err       error
		reason    string
		retryable bool
		check     func(tb testing.TB, got ran, reason string)
	}{
		"transient": {func(testing.TB) nntp.Answer { return nntp.Failed() }, errArticle, "could not be checked", true, refused},
		"not found": {answertest.NotFound, errArticle, "could not be checked", true, refused},
		"no answer": {func(testing.TB) nntp.Answer { return nntp.Answer{} }, nil, "could not be checked", true, refused},
		"found, errored": {
			func(testing.TB) nntp.Answer { return nntp.Found() }, errors.New("decode"), "could not be checked", true, refused,
		},
		"corrupt": {answertest.Corrupt, errArticle, "content was rejected", false, contentRejected},
	} {
		for _, part := range []int{0, 1, 3} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := newSite(t)
				file := s.post("Movie.mkv", video(4*testPart))
				s.source.change([]string{file.ids[part]}, func(e *served) { e.answer, e.err = row.answer(t), row.err })
				if part == 1 {
					s.source.change([]string{file.ids[3]}, func(e *served) { e.answer, e.err = row.answer(t), row.err })
				}
				got := s.run("Release.nzb")
				row.check(t, got, row.reason)
				if got.Retryable != row.retryable {
					t.Fatalf("retryable = %v", got.Retryable)
				}
			})
		}
	}
}

func TestAMissBesideATransientIsNoVerdict(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	lost := s.post("Show.E01.mkv", video(2*testPart))
	shaky := s.post("Show.E02.mkv", video(2*testPart+1))
	s.source.drop(lost.ids...)
	s.source.change(shaky.ids, func(e *served) { e.answer, e.err = nntp.Failed(), errArticle })
	got := s.run("Show.nzb")
	refused(t, got, "could not be checked")
	if !got.Retryable {
		t.Fatal("a transient failure is retryable")
	}
}

func TestMisplacedArticlesAreALayoutError(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(e *served){
		"another position": func(e *served) { e.article.Meta.Begin++ },
		"short data":       func(e *served) { e.article.Data = e.article.Data[:10] },
		"no part sizes": func(e *served) {
			e.article.Meta.PartSize, e.article.Meta.Begin, e.article.Meta.End = 0, 0, 0
		},
		"impossible sizes": func(e *served) { e.article.Meta.Size = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			file := s.post("Movie.mkv", video(3*testPart))
			s.source.change(file.ids[:1], edit)
			got := s.run("Release.nzb")
			contentRejected(t, got, "do not fit the NZB layout")
		})
	}
}

func TestAPanickingSourceRejects(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	data := video(3 * testPart)
	file := s.post("Movie.mkv", data)
	s.source.change(file.ids[:1], func(e *served) { e.panics = true })
	got := s.run("Release.nzb")
	if got.ReleaseVerdict != (outcome.ReleaseVerdict{}) {
		t.Fatalf("panic produced verdict %v, want none", got.ReleaseVerdict)
	}
	if got.FailureReason == "" || got.NZBMetaID != "" || slices.ContainsFunc(got.writer.written, nil) {
		t.Fatalf("result = %+v", got.PipelineResult)
	}
}

func TestAnUnstoredManifestIsRetryable(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.mkv", video(testPart))
	writer := &memoryWriter{err: errors.New("disk full")}
	pipeline, err := NewPipeline(s.source, writer, Config{})
	if err != nil {
		t.Fatal(err)
	}
	got := pipeline.Run(t.Context(), Request{ID: "x", Filename: "r.nzb", Content: s.document(), Rules: rules()})
	if got.NZBMetaID != "" || !got.Retryable || got.FailureReason != reasonUnstored+": disk full" || got.Files != nil {
		t.Fatalf("result = %+v", got)
	}
}

func TestBadRequests(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.mkv", video(testPart))
	refused(t, s.run("r.nzb", func(r *Request, _ *Config) { r.ID = "" }), reasonNoID)
	refused(t, s.run("r.nzb", func(r *Request, _ *Config) { r.Content = []byte("<nzb") }), reasonUnreadable)
	if _, err := NewPipeline(nil, &memoryWriter{}, Config{}); err == nil {
		t.Error("a pipeline without articles")
	}
	if _, err := NewPipeline(s.source, nil, Config{}); err == nil {
		t.Error("a pipeline without a writer")
	}
}

func TestTheManifestDescribesTheRelease(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	data := video(2 * testPart)
	s.post("Movie.mkv", data)
	got := s.run("The Film.nzb")
	s.expect(got, map[string][]byte{"The Film.mkv": data})
	m := got.manifest
	if m.ID != "meta-1" || m.Name != "The Film" || m.TotalSize != int64(len(data)) ||
		m.DatePosted.Unix() != 1700000000 {
		t.Fatalf("manifest = %+v", m)
	}
	if !slices.Equal(m.Groups, []string{"alt.binaries.test"}) || !slices.Equal(m.Files[0].Groups, m.Groups) {
		t.Fatalf("groups = %v", m.Groups)
	}
	if m.Files[0].SegmentSize != testPart || m.Files[0].Segments[0].Group != "alt.binaries.test" {
		t.Fatalf("file = %+v", m.Files[0])
	}
}

func TestOneFileMissingAndTransientPartsIsNoVerdict(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.source.drop(s.post("Movie.mkv.001", video(testPart)).ids...)
	s.source.change(s.post("Movie.mkv.002", video(testPart+1)).ids, func(e *served) {
		e.answer, e.err = nntp.Failed(), errArticle
	})
	got := s.run("Release.nzb")
	refused(t, got, "could not be checked")
	if !got.Retryable {
		t.Fatal("a transient part is retryable")
	}
}

func TestAnUnreadableUnidentifiedFileHoldsBackTheRelease(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.mkv", video(2*testPart))
	s.source.change(s.post("Zk3j9QmP2xLa7", video(testPart)).ids, func(e *served) {
		e.answer, e.err = nntp.Failed(), errArticle
	})
	got := s.run("Release.nzb")
	refused(t, got, "could not be checked")
	if !got.Retryable {
		t.Fatal("a transient file is retryable")
	}
}
