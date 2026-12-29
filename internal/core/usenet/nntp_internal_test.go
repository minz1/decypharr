package usenet

import (
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
)

func provider(tb testing.TB, backbone string, reply func(command, messageID string) string) (
	*nntpd.Server, config.UsenetProvider,
) {
	tb.Helper()
	server, err := nntpd.New(nntpd.Config{Reply: reply})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(server.Close)
	host, port := server.Addr()
	return server, config.UsenetProvider{Host: host, Port: port, Backbone: backbone, MaxConnections: 2}
}

func overNNTP(tb testing.TB, s *site, providers ...config.UsenetProvider) ran {
	tb.Helper()
	root := task.NewRoot(tb.Context(), "test", zerolog.Nop())
	tb.Cleanup(func() {
		root.Close()
		<-root.Done()
	})
	cfg := &config.Config{Usenet: config.Usenet{Providers: providers}}
	client, err := nntp.NewClient(root.Child("nntp"), cfg, zerolog.Nop())
	if err != nil {
		tb.Fatal(err)
	}
	writer := &memoryWriter{}
	pipeline, err := NewPipeline(NewNNTPArticles(client), writer, Config{})
	if err != nil {
		tb.Fatal(err)
	}
	request := Request{ID: "meta-1", Filename: "Release.nzb", Content: s.document(), Rules: rules()}
	out := ran{PipelineResult: pipeline.Run(tb.Context(), request), writer: writer}
	if len(writer.written) == 1 {
		out.manifest = writer.written[0]
	}
	return out
}

func serve(server *nntpd.Server, s *site, file *upload) {
	for _, id := range file.ids {
		article := s.source.articles[id].article
		meta := article.Meta
		server.AddArticle("<"+id+">", nntpd.Encode(article.Data, meta.Name, int(meta.Part), meta.Size, meta.Begin-1))
	}
}

func TestOverNNTPAPresentReleaseIsPublished(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	data := video(2*testPart + 9)
	server, one := provider(t, "one", nil)
	serve(server, s, s.post("Movie.mkv", data))
	s.expect(overNNTP(t, s, one), map[string][]byte{"Release.mkv": data})
}

func TestOverNNTPAMissOnEveryProviderIsReported(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	s.post("Movie.mkv", video(2*testPart))
	_, one := provider(t, "one", nil)
	_, two := provider(t, "two", nil)
	articlesMissing(t, overNNTP(t, s, one, two))
}

func TestOverNNTPAMissBesideAFailingProviderIsNoVerdict(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"BODY", "STAT"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			s := newSite(t)
			file := s.post("Movie.mkv", video(2*testPart))
			reply := func(got, id string) string {
				if strings.Contains(id, file.ids[1]) && got != "STAT" && command == "STAT" {
					return ""
				}
				if got == command {
					return "503 program fault"
				}
				return ""
			}
			healthy, one := provider(t, "one", nil)
			shaky, two := provider(t, "two", reply)
			if command == "STAT" {
				for _, server := range []*nntpd.Server{healthy, shaky} {
					serve(server, s, &upload{ids: file.ids[:1]})
				}
			}
			got := overNNTP(t, s, one, two)
			refused(t, got, "could not be checked")
			if !got.Retryable {
				t.Fatal("a failing provider is retryable")
			}
		})
	}
}
