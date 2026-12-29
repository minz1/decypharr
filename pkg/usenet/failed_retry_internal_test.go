package usenet

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/puzpuzpuz/xsync/v4"

	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
	"github.com/sirrobot01/decypharr/pkg/usenet/fs/reader"
)

const (
	retrySegSize = 16 << 10
	retryArticle = "<retry-0@nntpd>"
	retryFile    = "movie.mkv"
)

type retryRig struct {
	srv    *nntpd.Server
	u      *Usenet
	source Source
	key    string
}

func newRetryRig(t *testing.T, opts ...nntp.ClientOption) retryRig {
	t.Helper()
	return newReplyRig(t, nil, opts...)
}

func newReplyRig(t *testing.T, reply func(command, messageID string) string, opts ...nntp.ClientOption) retryRig {
	t.Helper()
	srv, err := nntpd.New(nntpd.Config{Reply: reply})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	file := meta.File{
		Name: retryFile, Size: retrySegSize, Type: meta.TypeMedia, Stored: true,
		Segments: []meta.Segment{{
			Number: 1, MessageID: retryArticle, Bytes: retrySegSize, EndOffset: retrySegSize - 1,
		}},
	}
	u, source := newReadAheadUsenet(t, srv, file, opts...)
	return retryRig{srv: srv, u: u, source: source, key: source.key()}
}

func (r retryRig) open(t *testing.T) (*FileHandle, error) {
	t.Helper()
	h, err := r.u.OpenFile(t.Context(), r.source, RetentionDelivery)
	if err == nil {
		t.Cleanup(func() { _ = h.Close() })
	}
	return h, err
}

func (r retryRig) read(t *testing.T, h *FileHandle) error {
	t.Helper()
	got := make([]byte, retrySegSize)
	_, err := h.ReadAtContext(t.Context(), got, 0)
	if err == nil && !bytes.Equal(got, nntpd.Pattern(0, retrySegSize)) {
		t.Fatal("the read returned the wrong bytes")
	}
	return err
}

func (r retryRig) addArticle() {
	r.srv.AddArticle(retryArticle, nntpd.Encode(nntpd.Pattern(0, retrySegSize), retryFile, 1, retrySegSize, 0))
}

func (r retryRig) endWait(t *testing.T) {
	t.Helper()
	_, ok := r.u.failedFiles.Compute(r.key, func(old failedFile, loaded bool) (failedFile, xsync.ComputeOp) {
		if !loaded {
			return old, xsync.CancelOp
		}
		old.until = time.Now().Add(-time.Second)
		return old, xsync.UpdateOp
	})
	if !ok {
		t.Fatal("the failed read was not remembered")
	}
}

func (r retryRig) failOnce(t *testing.T) *FileHandle {
	t.Helper()
	h, err := r.open(t)
	if err != nil {
		t.Fatal(err)
	}
	if readErr := r.read(t, h); !customerror.IsArticleNotFoundError(readErr) {
		t.Fatalf("read of a missing article = %v, want article not found", readErr)
	}
	return h
}

func TestWarmEntryIsRefusedDuringTheWaitAndRetriedAfterIt(t *testing.T) {
	t.Parallel()
	r := newRetryRig(t)
	failed := r.failOnce(t)
	warm := failed.entry
	_ = failed.Close()
	r.addArticle()
	if _, err := r.open(t); !customerror.IsArticleNotFoundError(err) {
		t.Fatalf("open during the wait = %v, want article not found", err)
	}

	r.endWait(t)
	h, err := r.open(t)
	if err != nil {
		t.Fatalf("open after the wait: %v", err)
	}
	if h.entry != warm {
		t.Fatal("the warm entry was not reused, so this test proves nothing")
	}
	if _, ok := r.u.failedFiles.Load(r.key); !ok {
		t.Fatal("opening the file cleared its failure before any read worked")
	}
	if readErr := r.read(t, h); readErr != nil {
		t.Fatalf("read after the article came back: %v", readErr)
	}
	if _, ok := r.u.failedFiles.Load(r.key); ok {
		t.Fatal("a good read of the missing part kept the failure record")
	}
}

func TestOpenHandleRetriesAfterTheWait(t *testing.T) {
	t.Parallel()
	r := newRetryRig(t)
	h := r.failOnce(t)
	r.addArticle()
	if err := r.read(t, h); !customerror.IsArticleNotFoundError(err) {
		t.Fatalf("read during the wait = %v, want the remembered answer", err)
	}
	r.endWait(t)
	if err := r.read(t, h); err != nil {
		t.Fatalf("read after the wait: %v", err)
	}
}

func TestFailedRetryDoublesTheWait(t *testing.T) {
	t.Parallel()
	r := newRetryRig(t)
	h := r.failOnce(t)
	r.endWait(t)
	if err := r.read(t, h); !customerror.IsArticleNotFoundError(err) {
		t.Fatalf("read of a still missing article = %v", err)
	}
	failed, ok := r.u.failedFiles.Load(r.key)
	if !ok || failed.wait != 2*failedFileRetry || failed.retrying {
		t.Fatalf("record after a failed retry = %+v, want a %s wait", failed, 2*failedFileRetry)
	}
}

func TestOnlyAReadOfTheMissingPartEndsTheRetry(t *testing.T) {
	t.Parallel()
	missing := &reader.MissingSegmentError{Offset: 100, Length: 50, Err: errors.New("gone")}
	failed := failedFile{err: missing, retrying: true}
	for _, tt := range []struct {
		off, n int64
		want   bool
	}{
		{0, 100, false},
		{0, 101, true},
		{149, 10, true},
		{150, 10, false},
	} {
		if got := failed.recoveredBy(tt.off, tt.n); got != tt.want {
			t.Errorf("read of %d bytes at %d ends the retry: %t, want %t", tt.n, tt.off, got, tt.want)
		}
	}
	failed.retrying = false
	if failed.recoveredBy(100, 50) {
		t.Error("a read before the retry cleared the failure")
	}
}
