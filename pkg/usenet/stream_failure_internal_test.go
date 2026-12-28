package usenet

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/puzpuzpuz/xsync/v4"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

type failureRig struct {
	u    *Usenet
	file *storage.NZBFile
	key  string
}

func newFailureRig() failureRig {
	file := &storage.NZBFile{
		NzbID:    "download-1",
		Name:     "movie.mkv",
		Segments: []storage.NZBSegment{{MessageID: "segment-1"}},
	}
	return failureRig{
		u:    &Usenet{failedFiles: xsync.NewMap[string, failedFile]()},
		file: file,
		key:  fsKey(file.NzbID, file.Name),
	}
}

func (r failureRig) fail() {
	r.u.markFailed(r.key, &nntp.Error{Type: nntp.ErrorTypeArticleNotFound})
}

func (r failureRig) assertRefusedFor(t *testing.T, wait time.Duration) {
	t.Helper()
	<-time.After(wait - time.Second)
	if err := r.u.preStreamChecks(r.file); !customerror.IsArticleNotFoundError(err) {
		t.Fatalf("error before the %s wait ended = %v, want typed article-not-found", wait, err)
	}
	<-time.After(time.Second)
	if err := r.u.preStreamChecks(r.file); err != nil {
		t.Fatalf("error after the %s wait = %v, want a new try", wait, err)
	}
}

func TestPreStreamChecksPreservesArticleNotFoundClassification(t *testing.T) {
	t.Parallel()
	r := newFailureRig()
	r.fail()
	if err := r.u.preStreamChecks(r.file); !customerror.IsArticleNotFoundError(err) {
		t.Fatalf("error = %v, want typed article-not-found", err)
	}
}

func TestFailedFileRetryDoublesUpToADay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newFailureRig()
		for _, wait := range []time.Duration{
			30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour,
			16 * time.Hour, 24 * time.Hour, 24 * time.Hour,
		} {
			r.fail()
			r.assertRefusedFor(t, wait)
		}
	})
}

func TestSecondFailureInTheSameWaitChangesNothing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newFailureRig()
		r.fail()
		time.Sleep(20 * time.Minute)
		r.fail()
		r.assertRefusedFor(t, 10*time.Minute)
	})
}

func TestOldFailureIsForgotten(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newFailureRig()
		r.fail()
		r.assertRefusedFor(t, 30*time.Minute)
		r.fail()
		time.Sleep(time.Hour + 24*time.Hour)
		if err := r.u.preStreamChecks(r.file); err != nil {
			t.Fatalf("error = %v, want a new try", err)
		}
		if _, ok := r.u.failedFiles.Load(r.key); ok {
			t.Fatal("the old failure was kept")
		}
		r.fail()
		r.assertRefusedFor(t, 30*time.Minute)
	})
}
