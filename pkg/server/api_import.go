package server

import (
	"cmp"
	"context"
	"fmt"
	"mime/multipart"
	"net/http"
	"strings"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/profile"
	"github.com/sirrobot01/decypharr/internal/utils"
)

const (
	maxAddBody      = 256 << 20
	multipartMemory = 32 << 20
	maxTorrentFile  = 32 << 20
	maxNZBFile      = 128 << 20
)

type addResult struct {
	Name  string `json:"name"`
	ID    string `json:"id"`
	Phase string `json:"phase,omitempty"`
	Error string `json:"error,omitempty"`
}

type addOptions struct {
	base          api.AddRequest
	stripTrackers bool
}

type addSource struct {
	name string
	read func(ctx context.Context) (api.AddRequest, error)
}

func parseAddOptions(r *http.Request) (addOptions, error) {
	action := profile.DownloadAction(r.FormValue("action"))
	if action != "" && !action.Valid() {
		return addOptions{}, fmt.Errorf("unknown action %q", action)
	}
	return addOptions{
		base: api.AddRequest{
			Category:         strings.TrimSpace(cmp.Or(r.FormValue("category"), r.FormValue("arr"))),
			Provider:         r.FormValue("debrid"),
			DownloadAction:   action,
			DownloadUncached: queryBool(r.Form, "downloadUncached"),
			Manual:           true,
		},
		stripTrackers: boolOr(queryBool(r.Form, "rmTrackerUrls"), false),
	}, nil
}

func nonEmptyLines(text string) []string {
	var lines []string
	for line := range strings.SplitSeq(text, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

func (s *Server) handleAddContent(w http.ResponseWriter, r *http.Request) {
	if err := utils.ParseBoundedMultipartForm(w, r, maxAddBody, multipartMemory); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	options, err := parseAddOptions(r)
	if err != nil {
		s.sendJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	results := []addResult{}
	for _, source := range s.addSources(r, options) {
		results = append(results, s.addOne(r.Context(), source))
	}
	utils.JSONResponse(w, results, http.StatusOK)
}

func (s *Server) addSources(r *http.Request, options addOptions) []addSource {
	var out []addSource
	for _, link := range nonEmptyLines(r.FormValue("urls")) {
		out = append(out, addSource{link, func(ctx context.Context) (api.AddRequest, error) {
			return s.torrentFromLink(ctx, link, options)
		}})
	}
	for _, upload := range r.MultipartForm.File["files"] {
		out = append(out, addSource{upload.Filename, func(context.Context) (api.AddRequest, error) {
			content, err := readUpload(upload, maxTorrentFile)
			if err != nil {
				return api.AddRequest{}, err
			}
			return options.base.WithTorrentUpload(upload.Filename, content, options.stripTrackers)
		}})
	}
	for _, link := range nonEmptyLines(r.FormValue("nzbURLs")) {
		out = append(out, addSource{link, func(ctx context.Context) (api.AddRequest, error) {
			fetched, err := s.fetcher.Get(ctx, link, maxNZBFile)
			if err != nil {
				return api.AddRequest{}, err
			}
			return options.base.WithNZB(fetched.Name, fetched.Content)
		}})
	}
	for _, upload := range r.MultipartForm.File["nzbFiles"] {
		out = append(out, addSource{upload.Filename, func(context.Context) (api.AddRequest, error) {
			content, err := readUpload(upload, maxNZBFile)
			if err != nil {
				return api.AddRequest{}, err
			}
			return options.base.WithNZB(upload.Filename, content)
		}})
	}
	return out
}

func (s *Server) torrentFromLink(ctx context.Context, link string, options addOptions) (api.AddRequest, error) {
	if strings.HasPrefix(link, api.MagnetPrefix) {
		return options.base.WithMagnet(link, options.stripTrackers)
	}
	fetched, err := s.fetcher.Get(ctx, link, maxTorrentFile)
	switch {
	case err != nil:
		return api.AddRequest{}, err
	case fetched.Magnet != "":
		return options.base.WithMagnet(fetched.Magnet, options.stripTrackers)
	}
	return options.base.WithTorrent("", fetched.Content, options.stripTrackers)
}

func (s *Server) addOne(ctx context.Context, source addSource) addResult {
	request, err := source.read(ctx)
	if err != nil {
		return addResult{Name: source.name, Error: source.name + ": " + err.Error()}
	}
	result, err := s.service.Runtime.Commander().Add(ctx, request)
	switch {
	case err != nil:
		s.logger.Error().Err(err).Str("release", request.ReleaseName).Msg("Failed to add a release")
		return addResult{Name: request.ReleaseName, Error: request.ReleaseName + ": it could not be added"}
	case result.Status != api.AddAccepted:
		return addResult{Name: request.ReleaseName, Error: request.ReleaseName + ": " + result.Detail}
	}
	st := result.Grab.State
	return addResult{Name: st.ReleaseName, ID: st.ID, Phase: st.Phase.String()}
}

func readUpload(header *multipart.FileHeader, limit int64) ([]byte, error) {
	if header.Size > limit {
		return nil, fmt.Errorf("the file is larger than %d bytes", limit)
	}
	file, err := header.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	content := make([]byte, header.Size)
	if _, err = file.ReadAt(content, 0); err != nil {
		return nil, err
	}
	return content, nil
}
