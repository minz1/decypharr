package webdav

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/core/runtime"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
)

func testConfig(t *testing.T) *config.Store {
	t.Helper()
	loaded, err := config.Load(t.TempDir(), config.MapEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	return config.NewStore(loaded)
}

// Generated files (version.txt) are served as nosniff attachments, with
// range and conditional-request support.
func TestHandleDownloadServesGeneratedContent(t *testing.T) {
	t.Parallel()
	shown := librarytest.New(t)
	h := NewHandler(shown, testConfig(t), zerolog.Nop())
	info, _ := shown.GetEntryChildren("version.txt")
	if info == nil || info.IsRemote() {
		t.Fatalf("version.txt = %+v, want generated content", info)
	}
	content := string(info.Content())

	w := httptest.NewRecorder()
	h.handleDownload(info, w, httptest.NewRequest(http.MethodGet, "/version.txt", nil))
	resp := w.Result()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != content {
		t.Fatalf("GET = %d %q, want 200 %q", resp.StatusCode, body, content)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") ||
		resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("headers = %v", resp.Header)
	}

	ranged := httptest.NewRequest(http.MethodGet, "/version.txt", nil)
	ranged.Header.Set("Range", "bytes=0-1")
	w = httptest.NewRecorder()
	h.handleDownload(info, w, ranged)
	if w.Code != http.StatusPartialContent || w.Body.String() != content[:2] {
		t.Fatalf("range GET = %d %q, want 206 %q", w.Code, w.Body.String(), content[:2])
	}

	conditional := httptest.NewRequest(http.MethodGet, "/version.txt", nil)
	conditional.Header.Set("If-None-Match", resp.Header.Get("ETag"))
	w = httptest.NewRecorder()
	h.handleDownload(info, w, conditional)
	if w.Code != http.StatusNotModified {
		t.Fatalf("conditional GET = %d, want 304", w.Code)
	}
}

func TestDeleteAnswersWhatTheLibrarySaid(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		refusal error
		want    int
	}{
		"removed": {want: http.StatusNoContent},
		"in use":  {refusal: runtime.ErrItemInUse, want: http.StatusConflict},
		"gone":    {refusal: runtime.ErrNoLibraryItem, want: http.StatusNotFound},
		"broken":  {refusal: io.ErrUnexpectedEOF, want: http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shown, shelf := librarytest.Open(
				t,
				library.Config{},
				librarytest.Item("hash", "Movie", librarytest.File("a.mkv", 1)),
			)
			shelf.Refuse(tc.refusal)
			info, err := shown.GetTorrentEntry("Movie")
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			h := NewHandler(shown, testConfig(t), zerolog.Nop())
			h.handler(info, nil, w, httptest.NewRequest(http.MethodDelete, "/__all__/Movie", nil))
			if w.Code != tc.want {
				t.Errorf("DELETE = %d, want %d", w.Code, tc.want)
			}
		})
	}
}
