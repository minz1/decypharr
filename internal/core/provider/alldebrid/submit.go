package alldebrid

import (
	"context"
	"net/url"
	"strconv"

	"github.com/sirrobot01/decypharr/internal/core/provider"
	wire "github.com/sirrobot01/decypharr/pkg/debrid/providers/alldebrid"
)

type uploaded struct {
	id    int
	ready bool
}

func (c *Client) Submit(ctx context.Context, request provider.SubmitRequest) provider.SubmitResult {
	if !request.Submittable() {
		return provider.SubmitResult{}
	}
	upload := c.uploadMagnet
	if len(request.TorrentBytes) > 0 {
		upload = c.uploadTorrent
	}
	accepted, fault := upload(ctx, request)
	if fault.Failed() {
		return c.Refused(fault)
	}
	id := strconv.Itoa(accepted.id)
	if accepted.id <= 0 {
		return c.Unnamed()
	}
	reading := provider.Reading{State: provider.StateDownloading}
	if accepted.ready {
		reading.State = provider.StateDownloaded
	}
	return c.Judge(request, c.Added(id), reading)
}

func (c *Client) uploadMagnet(ctx context.Context, request provider.SubmitRequest) (uploaded, provider.Fault) {
	form := url.Values{"magnets[]": {request.MagnetLink()}}
	reply, fault := c.call(ctx, provider.PostForm("/v4/magnet/upload", form))
	if fault.Failed() {
		return uploaded{}, fault
	}
	var response wire.UploadMagnetResponse
	if fault = reply.Decode(&response); fault.Failed() {
		return uploaded{}, fault
	}
	magnets := response.Data.Magnets
	switch {
	case len(magnets) == 0:
		return uploaded{}, provider.TransientFault("AllDebrid returned no magnet")
	case magnets[0].Error != nil:
		return uploaded{}, apiError{Code: magnets[0].Error.Code, Message: magnets[0].Error.Message}.fault()
	}
	return uploaded{id: magnets[0].ID, ready: magnets[0].Ready}, provider.Fault{}
}

func (c *Client) uploadTorrent(ctx context.Context, request provider.SubmitRequest) (uploaded, provider.Fault) {
	call, fault := provider.PostFile("/v4/magnet/upload/file", provider.Upload{
		Field: "files[]", Filename: "torrent.torrent", Content: request.TorrentBytes,
	})
	if fault.Failed() {
		return uploaded{}, fault
	}
	reply, fault := c.call(ctx, call)
	if fault.Failed() {
		return uploaded{}, fault
	}
	var response wire.UploadFileResponse
	if fault = reply.Decode(&response); fault.Failed() {
		return uploaded{}, fault
	}
	files := response.Data.Files
	switch {
	case len(files) == 0:
		return uploaded{}, provider.TransientFault("AllDebrid returned no file")
	case files[0].Error != nil:
		return uploaded{}, apiError{Code: files[0].Error.Code, Message: files[0].Error.Message}.fault()
	}
	return uploaded{id: files[0].ID, ready: files[0].Ready}, provider.Fault{}
}
