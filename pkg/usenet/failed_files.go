package usenet

import (
	"errors"
	"time"

	"github.com/puzpuzpuz/xsync/v4"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/usenet/fs/reader"
)

const (
	failedFileRetry    = 30 * time.Minute
	failedFileMaxRetry = 24 * time.Hour
)

type failedFile struct {
	err      error
	wait     time.Duration
	until    time.Time
	retrying bool
}

func (f failedFile) expired(now time.Time) bool {
	return !now.Before(f.until.Add(failedFileMaxRetry))
}

func (f failedFile) refusal() error {
	if nntp.IsArticleNotFoundError(f.err) || customerror.IsArticleNotFoundError(f.err) {
		return customerror.NewArticleNotFoundError(f.err)
	}
	return customerror.NewSilentError(f.err).Permanent()
}

func (f failedFile) recoveredBy(off, n int64) bool {
	missing, ok := errors.AsType[*reader.MissingSegmentError](f.err)
	return ok && f.retrying && off < missing.Offset+missing.Length && missing.Offset < off+n
}

func (u *Usenet) markFailed(key string, err error) {
	now := time.Now()
	u.failedFiles.Compute(key, func(old failedFile, loaded bool) (failedFile, xsync.ComputeOp) {
		wait := failedFileRetry
		switch {
		case !loaded || old.expired(now):
		case now.Before(old.until):
			return old, xsync.CancelOp
		default:
			wait = min(old.wait+old.wait, failedFileMaxRetry)
		}
		return failedFile{err: err, wait: wait, until: now.Add(wait)}, xsync.UpdateOp
	})
}

func (u *Usenet) coolingDown(key string) (failedFile, bool) {
	if _, ok := u.failedFiles.Load(key); !ok {
		return failedFile{}, false
	}
	now := time.Now()
	cooling := false
	failed, _ := u.failedFiles.Compute(key, func(old failedFile, loaded bool) (failedFile, xsync.ComputeOp) {
		cooling = loaded && now.Before(old.until)
		switch {
		case !loaded, cooling:
			return old, xsync.CancelOp
		case old.expired(now):
			u.forgetFailedSegments(key)
			return old, xsync.DeleteOp
		case old.retrying:
			return old, xsync.CancelOp
		}
		u.forgetFailedSegments(key)
		old.retrying = true
		return old, xsync.UpdateOp
	})
	return failed, cooling
}

func (u *Usenet) checkNotFailed(key string) error {
	if failed, cooling := u.coolingDown(key); cooling {
		return failed.refusal()
	}
	return nil
}

func (u *Usenet) forgetFailedSegments(key string) {
	for _, retention := range []Retention{RetentionWindow, RetentionRewind, RetentionDelivery} {
		if entry, ok := u.fs.Load(retentionKey(key, retention)); ok {
			entry.forgetFailedSegments()
		}
	}
}

func (fe *fsEntry) forgetFailedSegments() {
	fe.lifecycleMu.Lock()
	readerAt := fe.reader
	fe.lifecycleMu.Unlock()
	if failing, ok := readerAt.(interface{ ForgetFailedSegments() }); ok {
		failing.ForgetFailedSegments()
	}
}

func (u *Usenet) markRecovered(key string, off, n int64) {
	if failed, ok := u.failedFiles.Load(key); !ok || !failed.recoveredBy(off, n) {
		return
	}
	u.failedFiles.Compute(key, func(old failedFile, loaded bool) (failedFile, xsync.ComputeOp) {
		if !loaded || !old.recoveredBy(off, n) {
			return old, xsync.CancelOp
		}
		return old, xsync.DeleteOp
	})
}
