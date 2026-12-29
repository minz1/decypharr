package usenet

import (
	"bytes"
	"sync/atomic"
	"testing"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
)

func usenetReads() map[string]func(t *testing.T, r retryRig) ([]byte, error) {
	return map[string]func(t *testing.T, r retryRig) ([]byte, error){
		"handle": func(t *testing.T, r retryRig) ([]byte, error) {
			t.Helper()
			h, err := r.open(t)
			if err != nil {
				return nil, err
			}
			got := make([]byte, retrySegSize)
			_, err = h.ReadAtContext(t.Context(), got, 0)
			return got, err
		},
		"stream": func(t *testing.T, r retryRig) ([]byte, error) {
			t.Helper()
			var got bytes.Buffer
			err := r.u.Stream(t.Context(), "nzb", retryFile, 0, retrySegSize-1, &got)
			return got.Bytes(), err
		},
		"download": func(t *testing.T, r retryRig) ([]byte, error) {
			t.Helper()
			var got bytes.Buffer
			err := r.u.Download(t.Context(), "nzb", retryFile, &got, nil)
			return got.Bytes(), err
		},
	}
}

func TestAnUnprovenMissIsATransientReadError(t *testing.T) {
	t.Parallel()
	for name, read := range usenetReads() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var unproven atomic.Bool
			unproven.Store(true)
			r := newReplyRig(t, func(command, messageID string) string {
				if unproven.Load() {
					return unprovenMissReply(command, messageID)
				}
				return ""
			})
			r.addArticle()

			_, err := read(t, r)
			if err == nil || ArticleMissing(err) || nntp.IsArticleNotFoundError(err) ||
				customerror.IsArticleNotFoundError(err) || customerror.IsPermanentError(err) {
				t.Fatalf("read = %v, want an error that can be retried", err)
			}
			if failed, ok := r.u.failedFiles.Load(r.key); ok {
				t.Fatalf("the file was remembered as failed: %v", failed.err)
			}
			unproven.Store(false)
			got, err := read(t, r)
			if err != nil || !bytes.Equal(got, nntpd.Pattern(0, retrySegSize)) {
				t.Fatalf("read once the provider answers = %d bytes, %v", len(got), err)
			}
		})
	}
}

func TestAProvenMissIsReportedAndRemembered(t *testing.T) {
	t.Parallel()
	for name, read := range usenetReads() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRetryRig(t)
			_, err := read(t, r)
			if !ArticleMissing(err) {
				t.Fatalf("read = %v, want a proven missing article", err)
			}
			_, remembered := r.u.failedFiles.Load(r.key)
			if streams := name != "download"; remembered != streams ||
				customerror.IsArticleNotFoundError(err) != streams {
				t.Fatalf(
					"remembered = %t, error %v; only a stream remembers the miss and answers not found",
					remembered,
					err,
				)
			}
		})
	}
}
