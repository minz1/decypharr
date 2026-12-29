package alldebrid

import (
	"context"
	"strconv"
	"strings"

	"github.com/sirrobot01/decypharr/pkg/debrid/common"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func (ad *AllDebrid) Lookup(ctx context.Context, infohash string) (types.LookupResult, *types.Torrent) {
	var res TorrentsListResponse
	status, err := ad.doRequest(ctx, ad.client, "/magnet/status", nil, &res)
	if err != nil || ctx.Err() != nil || !common.IsSuccess(status) || res.Status != statusSuccess {
		return types.LookupUnknown, nil
	}
	for _, magnet := range res.Data.Magnets {
		if strings.EqualFold(magnet.Hash, infohash) {
			return types.LookupFound, ad.lookupTorrent(magnet)
		}
	}
	return types.LookupUnknown, nil
}

func (ad *AllDebrid) lookupTorrent(magnet magnetInfo) *types.Torrent {
	return &types.Torrent{
		ID:               strconv.Itoa(magnet.ID),
		Name:             types.SafeName(magnet.Filename, strconv.Itoa(magnet.ID)),
		Bytes:            magnet.Size,
		Status:           getAlldebridStatus(magnet.StatusCode),
		Filename:         types.SafeName(magnet.Filename, strconv.Itoa(magnet.ID)),
		OriginalFilename: types.SafeName(magnet.Filename, strconv.Itoa(magnet.ID)),
		Files:            make(map[string]types.File),
		InfoHash:         magnet.Hash,
		Debrid:           ad.config.Name,
		Added:            magnetAdded(magnet),
	}
}
