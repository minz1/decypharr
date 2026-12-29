package usenet

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/bandwidth"
	"github.com/sirrobot01/decypharr/internal/nntp"
)

func TestDecryptedDownloadWaitsForTheSpeedCap(t *testing.T) {
	t.Parallel()
	limiter := bandwidth.New(16 << 10)
	limiter.Take(1 << 30)
	r := newRetryRig(t, nntp.WithBandwidth(limiter))
	r.addArticle()
	r.u.prefetchSize = 0
	file, err := r.u.getFile("nzb", retryFile)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.u.downloadDecrypted(ctx, file, io.Discard, nil) }()

	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	giveUp := time.After(10 * time.Second)
	for r.srv.CompletedBodies.Load() == 0 {
		select {
		case <-poll.C:
		case <-giveUp:
			t.Fatal("the download never asked for its article")
		}
	}
	select {
	case downloadErr := <-done:
		t.Fatalf("the download did not wait for the speed cap: %v", downloadErr)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	if downloadErr := <-done; !errors.Is(downloadErr, context.Canceled) {
		t.Fatalf("cancelled download = %v", downloadErr)
	}
}
