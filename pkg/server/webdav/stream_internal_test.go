package webdav

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/library"
	"github.com/sirrobot01/decypharr/pkg/library/librarytest"
	"github.com/sirrobot01/decypharr/pkg/strm"
)

const testInfohash = "aabbccddeeff00112233445566778899aabbccdd"

func newStreamServer(t *testing.T) (*httptest.Server, *library.Entry, *config.Store) {
	t.Helper()
	settings := testConfig(t)
	item := librarytest.Item(testInfohash, "Movie.2023", librarytest.File("Movie.2023.mkv", 1234))
	r := chi.NewRouter()
	r.Mount("/stream", NewHandler(librarytest.New(t, item), settings, zerolog.Nop()).StreamRoutes())
	entry, store := library.NewEntry(item), settings
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv, entry, store
}

func streamURL(srv *httptest.Server, entry *library.Entry, sig string) string {
	fileID := entry.Files[0].ID
	u := srv.URL + "/stream/" + entry.ID + "/" + fileID + "/Movie.2023.mkv"
	if sig != "" {
		u += "?s=" + sig
	}
	return u
}

func TestStreamHeadServesFromStorageAlone(t *testing.T) {
	t.Parallel()
	srv, entry, _ := newStreamServer(t)

	resp, err := http.Head(streamURL(srv, entry, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Length"); got != "1234" {
		t.Errorf("Content-Length = %q", got)
	}
	if got := resp.Header.Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("Accept-Ranges = %q", got)
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	// ffprobe-style repeat probe with the cached validator.
	req, _ := http.NewRequest(http.MethodHead, streamURL(srv, entry, ""), nil)
	req.Header.Set("If-None-Match", etag)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotModified {
		t.Errorf("If-None-Match status = %d, want 304", resp2.StatusCode)
	}
}

func TestStreamAuth(t *testing.T) {
	t.Parallel()
	srv, entry, store := newStreamServer(t)
	cfg := store.Get()
	cfg.UseAuth = true
	cfg.EnableWebdavAuth = true

	// No signature: 401 with a Basic challenge.
	resp, err := http.Head(streamURL(srv, entry, ""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned status = %d, want 401", resp.StatusCode)
	}
	if resp.Header.Get("WWW-Authenticate") == "" {
		t.Error("missing WWW-Authenticate challenge")
	}

	// Tampered signature: still 401.
	resp, err = http.Head(streamURL(srv, entry, "deadbeef"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad-sig status = %d, want 401", resp.StatusCode)
	}

	// Valid signature: accepted.
	fileID := entry.Files[0].ID
	sig := strm.Sign(cfg.Strm.Secret, entry.ID, fileID)
	resp, err = http.Head(streamURL(srv, entry, sig))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("signed status = %d, want 200", resp.StatusCode)
	}

	// Auth off: signatures are not enforced.
	cfg.UseAuth = false
	resp, err = http.Head(streamURL(srv, entry, ""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auth-off status = %d, want 200", resp.StatusCode)
	}
}

func TestStreamUnknownIdentity(t *testing.T) {
	t.Parallel()
	srv, entry, _ := newStreamServer(t)

	resp, err := http.Head(srv.URL + "/stream/" + entry.ID + "/ffffffffffffffff/x.mkv")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown fileID status = %d, want 404", resp.StatusCode)
	}

	resp, err = http.Head(srv.URL + "/stream/0000000000000000000000000000000000000000/ffffffffffffffff/x.mkv")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown infohash status = %d, want 404", resp.StatusCode)
	}
}
