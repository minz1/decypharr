package nntp_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/bandwidth"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
)

func TestDownloadCapDelaysReadAheadAndNotPlayback(t *testing.T) {
	t.Parallel()
	const (
		limit     = 1 << 20
		messageID = "<capped@nntpd>"
	)
	server, err := nntpd.New(nntpd.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	payload := nntpd.Pattern(0, 768<<10)
	server.AddArticle(messageID, nntpd.Encode(payload, "movie.mkv", 1, int64(len(payload)), 0))
	host, port := server.Addr()

	limiter := bandwidth.New(limit)
	root := task.NewRoot(t.Context(), "test", zerolog.Nop())
	t.Cleanup(func() {
		root.Close()
		<-root.Done()
	})
	client, err := nntp.NewClient(root.Child("nntp"), &config.Config{Usenet: config.Usenet{
		Providers: []config.UsenetProvider{{Host: host, Port: port, MaxConnections: 1}},
	}}, zerolog.Nop(), nntp.WithBandwidth(limiter))
	if err != nil {
		t.Fatal(err)
	}

	fetch := func(workload nntp.Workload) time.Duration {
		t.Helper()
		start := time.Now()
		var got []byte
		fetchErr := client.ExecuteWithFailover(t.Context(), workload, func(conn *nntp.Connection) error {
			var bodyErr error
			got, bodyErr = conn.GetDecodedBody(messageID)
			return bodyErr
		})
		if fetchErr != nil {
			t.Fatal(fetchErr)
		}
		if !bytes.Equal(got, payload) {
			t.Fatal("the capped body does not match the article")
		}
		return time.Since(start)
	}

	fetch(nntp.WorkloadStreamDemand)
	debt := time.Now()
	if got := fetch(nntp.WorkloadStreamDemand); got > 400*time.Millisecond {
		t.Errorf("playback waited %s for the cap", got)
	}
	fetch(nntp.WorkloadStreamPrefetch)
	if got := time.Since(debt); got < 1500*time.Millisecond {
		t.Errorf("read-ahead finished %s after playback, faster than the cap allows", got)
	}
}
