package usenet

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/task"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/fs/reader"
)

func TestStreamWorkersFollowTheProviders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		providers []config.UsenetProvider
		want      int
	}{
		{"three quarters of the primaries", []config.UsenetProvider{{MaxConnections: 40}, {MaxConnections: 20}}, 45},
		{
			"backups do not count beside a primary",
			[]config.UsenetProvider{{MaxConnections: 40}, {MaxConnections: 20, Backup: true}},
			30,
		},
		{"backups count alone", []config.UsenetProvider{{MaxConnections: 20, Backup: true}}, 15},
		{"small accounts keep every connection", []config.UsenetProvider{{MaxConnections: 3}}, 3},
		{"never zero", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := streamWorkers(tc.providers); got != tc.want {
				t.Fatalf("streamWorkers = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestOpenFileFollowsTheReadAheadInItsContext(t *testing.T) {
	t.Parallel()
	const (
		segSize  = 16 << 10
		segCount = 60
		size     = segSize * segCount
	)
	srv, err := nntpd.New(nntpd.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	file := storage.NZBFile{Name: "movie.mkv", Size: size, FileType: storage.NZBFileTypeMedia, IsStored: true}
	for i := range segCount {
		off := int64(i * segSize)
		id := fmt.Sprintf("<ahead-%d@nntpd>", i)
		srv.AddArticle(id, nntpd.Encode(nntpd.Pattern(off, segSize), "movie.mkv", i+1, size, off))
		file.Segments = append(file.Segments, storage.NZBSegment{
			Number: i + 1, MessageID: id, Bytes: segSize, StartOffset: off, EndOffset: off + segSize - 1,
		})
	}
	u := newReadAheadUsenet(t, srv, file)

	ahead := &reader.ReadAhead{}
	ahead.Set(0, size, 0)
	h, err := u.OpenFileWithRetention(reader.WithReadAhead(t.Context(), ahead), "nzb", file.Name, RetentionDelivery)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()
	got := make([]byte, segSize)
	if _, readErr := h.ReadAtContext(t.Context(), got, 0); readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(got, nntpd.Pattern(0, segSize)) {
		t.Fatal("read returned wrong bytes")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for srv.CompletedBodies.Load() < segCount {
		select {
		case <-ctx.Done():
			t.Fatalf("fetched %d of %d segments up to the requested end", srv.CompletedBodies.Load(), segCount)
		case <-poll.C:
		}
	}
}

func newReadAheadUsenet(
	t *testing.T,
	srv *nntpd.Server,
	file storage.NZBFile,
	opts ...nntp.ClientOption,
) *Usenet {
	t.Helper()
	g := task.NewRoot(t.Context(), "test", zerolog.Nop())
	t.Cleanup(func() {
		ctx, cancel := task.Detached(t.Context(), 30*time.Second)
		defer cancel()
		_ = g.Stop(ctx)
	})
	host, port := srv.Addr()
	client, err := nntp.NewClient(g.Child("nntp"), &config.Config{Usenet: config.Usenet{
		Providers: []config.UsenetProvider{{Host: host, Port: port, MaxConnections: 4}},
	}}, zerolog.Nop(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	metaStore := &NZBStorage{metaDir: t.TempDir(), codec: testCodec(t), logger: zerolog.Nop()}
	if addErr := metaStore.AddNZB(&storage.NZB{ID: "nzb", Files: []storage.NZBFile{file}}); addErr != nil {
		t.Fatal(addErr)
	}
	scheduler, err := reader.NewFetchScheduler(g.Child("scheduler"), 4)
	if err != nil {
		t.Fatal(err)
	}
	pools, err := reader.NewPools(g.Child("pools"), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	return &Usenet{
		work:           g.Child("work"),
		bufferPools:    pools,
		fetchScheduler: scheduler,
		nntp:           client,
		nzbStorage:     metaStore,
		logger:         zerolog.Nop(),
		prefetchSize:   1 << 20,
		failedFiles:    xsync.NewMap[string, failedFile](),
		fs:             xsync.NewMap[string, *fsEntry](),
	}
}
