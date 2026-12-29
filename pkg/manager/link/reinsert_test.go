package link_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/customerror"
	debrid "github.com/sirrobot01/decypharr/pkg/debrid/common"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/manager/link"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

type deadOldClient struct {
	linkClient

	err error
}

func (c *deadOldClient) GetDownloadLink(ctx context.Context, id string, file *types.File) (types.DownloadLink, error) {
	if strings.HasPrefix(file.ID, "id-") {
		return types.DownloadLink{}, c.err
	}
	return c.linkClient.GetDownloadLink(ctx, id, file)
}

func TestAReadAfterAReinsertServesTheRequestedFileFromTheNewTorrent(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)

	for name, clientErr := range map[string]error{
		"hoster unavailable": customerror.ErrHosterUnavailable,
		"empty link":         nil,
	} {
		clients := xsync.NewMap[string, debrid.Client]()
		clients.Store("fake", &deadOldClient{url: server.URL, err: clientErr})
		reinserts := 0
		repaired := func(context.Context, *storage.Entry) (*storage.Entry, error) {
			reinserts++
			fresh := testEntry(true)
			placement := fresh.Providers["fake"]
			placement.ID = "torrent2"
			for fileName, file := range placement.Files {
				file.ID = "new-" + fileName
			}
			return fresh, nil
		}
		giveUp := func(*storage.Entry) { t.Errorf("%s: a repaired entry was given up", name) }
		service := link.New(clients, nil, repaired, giveUp, server.Client(), 0, nil, zerolog.Nop())
		entry := testEntry(true)

		got, err := service.GetLink(t.Context(), entry, "a.mkv")

		if err != nil || got.Filename != "a.mkv" || got.ID != "new-a.mkv" {
			t.Errorf("%s: GetLink = %q id %q, %v; want a.mkv from the new torrent", name, got.Filename, got.ID, err)
		}
		if reinserts != 1 {
			t.Errorf("%s: re-insertions = %d, want 1", name, reinserts)
		}
		if entry.Providers["fake"].ID != "torrent" {
			t.Errorf("%s: the caller's shared entry was changed", name)
		}
	}
}
