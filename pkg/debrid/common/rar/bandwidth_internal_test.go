package rar

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sirrobot01/decypharr/internal/bandwidth"
)

type cannedArchive []byte

func (c cannedArchive) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusPartialContent,
		Body:       io.NopCloser(bytes.NewReader(c)),
		Request:    req,
	}, nil
}

func TestArchiveReadsKeepToTheSpeedCap(t *testing.T) {
	t.Parallel()
	const size = 4 << 20
	synctest.Test(t, func(t *testing.T) {
		file := &HTTPFile{
			URL:      "http://archive.test/a.rar",
			client:   &http.Client{Transport: cannedArchive(make([]byte, size))},
			FileSize: size,
		}
		read := func(l *bandwidth.Limiter) time.Duration {
			start := time.Now()
			n, err := file.ReadAtContext(bandwidth.NewContext(t.Context(), l), make([]byte, size), 0)
			if err != nil || n != size {
				t.Fatalf("ReadAtContext = %d, %v; want %d", n, err, size)
			}
			return time.Since(start)
		}
		if took := read(nil); took != 0 {
			t.Fatalf("an uncapped read waited %s", took)
		}
		if took := read(bandwidth.New(1 << 20)); took < 3*time.Second || took > 5*time.Second {
			t.Fatalf("reading 4MiB at 1MiB/s took %s", took)
		}
	})
}
