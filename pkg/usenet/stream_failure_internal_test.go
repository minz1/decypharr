package usenet

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/puzpuzpuz/xsync/v4"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/nntp/answertest"
	"github.com/sirrobot01/decypharr/pkg/usenet/fs/reader"
)

type failureRig struct {
	u    *Usenet
	key  string
	gone error
}

func newFailureRig(t *testing.T) failureRig {
	t.Helper()
	notFound := &nntp.Error{Type: nntp.ErrorTypeArticleNotFound}
	return failureRig{
		gone: reader.ArticleError(0, 1, answertest.Missing(t), notFound),
		u: &Usenet{
			failedFiles: xsync.NewMap[string, failedFile](),
			fs:          xsync.NewMap[string, *fsEntry](),
		},
		key: fsKey("download-1", "movie.mkv"),
	}
}

func (r failureRig) fail() {
	r.u.markFailed(r.key, r.gone)
}

func (r failureRig) assertRefusedFor(t *testing.T, wait time.Duration) {
	t.Helper()
	<-time.After(wait - time.Second)
	if err := r.u.checkNotFailed(r.key); !customerror.IsArticleNotFoundError(err) {
		t.Fatalf("error before the %s wait ended = %v, want typed article-not-found", wait, err)
	}
	<-time.After(time.Second)
	if err := r.u.checkNotFailed(r.key); err != nil {
		t.Fatalf("error after the %s wait = %v, want a new try", wait, err)
	}
}

func TestFailedFilePreservesArticleNotFoundClassification(t *testing.T) {
	t.Parallel()
	r := newFailureRig(t)
	r.fail()
	if err := r.u.checkNotFailed(r.key); !customerror.IsArticleNotFoundError(err) {
		t.Fatalf("error = %v, want typed article-not-found", err)
	}
}

func TestFailedFileRetryDoublesUpToADay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newFailureRig(t)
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
		r := newFailureRig(t)
		r.fail()
		time.Sleep(20 * time.Minute)
		r.fail()
		r.assertRefusedFor(t, 10*time.Minute)
	})
}

func TestOldFailureIsForgotten(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := newFailureRig(t)
		r.fail()
		r.assertRefusedFor(t, 30*time.Minute)
		r.fail()
		time.Sleep(time.Hour + 24*time.Hour)
		if err := r.u.checkNotFailed(r.key); err != nil {
			t.Fatalf("error = %v, want a new try", err)
		}
		if _, ok := r.u.failedFiles.Load(r.key); ok {
			t.Fatal("the old failure was kept")
		}
		r.fail()
		r.assertRefusedFor(t, 30*time.Minute)
	})
}
