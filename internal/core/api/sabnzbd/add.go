package sabnzbd

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"

	"golang.org/x/net/html/charset"

	"github.com/sirrobot01/decypharr/internal/core/api"
	"github.com/sirrobot01/decypharr/internal/core/grab"
	"github.com/sirrobot01/decypharr/internal/core/profile"
)

const (
	fieldUpload   = "name"
	nzbExtension  = ".nzb"
	passwordOpen  = "{{"
	passwordClose = "}}"
	decimal       = 10
	int64Bits     = 64
)

type addReply struct {
	Status bool     `json:"status"`
	NzoIDs []string `json:"nzo_ids"`
	Error  string   `json:"error,omitempty"`
}

type document struct {
	filename string
	content  []byte
}

type loader func(ctx context.Context) (document, string)

func (h *handler) addFile(w http.ResponseWriter, r *http.Request, c call) {
	if !c.post {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var loaders []loader
	for _, upload := range c.form.Files(fieldUpload) {
		loaders = append(loaders, func(context.Context) (document, string) {
			return document{filename: upload.Filename, content: upload.Content}, ""
		})
	}
	if len(loaders) == 0 {
		writeError(w, http.StatusBadRequest, "No files uploaded")
		return
	}
	h.enqueue(w, r, c, loaders)
}

func (h *handler) addURL(w http.ResponseWriter, r *http.Request, c call) {
	if !c.post {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var loaders []loader
	for line := range strings.SplitSeq(c.value(fieldUpload), "\n") {
		if link := strings.TrimSpace(line); link != "" {
			loaders = append(loaders, func(ctx context.Context) (document, string) {
				return h.download(ctx, link)
			})
		}
	}
	if len(loaders) == 0 {
		writeError(w, http.StatusBadRequest, "URL is required")
		return
	}
	h.enqueue(w, r, c, loaders)
}

func (h *handler) download(ctx context.Context, link string) (document, string) {
	fetched, err := h.config.Fetcher.Get(ctx, link, h.config.Limits.File)
	switch {
	case err != nil:
		return document{}, err.Error()
	case fetched.Magnet != "":
		return document{}, "the link is a magnet, not an nzb"
	}
	return document{filename: fetched.Name, content: fetched.Content}, ""
}

func (h *handler) enqueue(w http.ResponseWriter, r *http.Request, c call, loaders []loader) {
	reply := addReply{NzoIDs: []string{}}
	var refused []string
	for _, load := range loaders {
		grabID, problem := h.admit(r.Context(), c, load)
		if problem != "" {
			refused = append(refused, problem)
			continue
		}
		reply.NzoIDs = append(reply.NzoIDs, grabID)
	}
	reply.Status = len(reply.NzoIDs) > 0
	reply.Error = strings.Join(refused, "; ")
	if reply.Status && reply.Error != "" {
		reply.Error = "Partial success: " + reply.Error
	}
	api.WriteJSON(w, http.StatusOK, reply)
}

func (h *handler) admit(ctx context.Context, c call, load loader) (string, string) {
	doc, problem := load(ctx)
	if problem != "" {
		return "", problem
	}
	size, err := inspect(doc.content)
	if err != nil {
		return "", doc.filename + ": " + err.Error()
	}
	name, password := releaseName(doc.filename)
	if explicit := c.form.Value("password"); explicit != "" {
		password = explicit
	}
	request := api.AddRequest{
		Protocol: grab.ProtocolNZB, Category: c.category(), ReleaseName: name,
		Source: doc.content, Size: size, Password: password,
	}
	if requested := profile.DownloadAction(c.value("action")); requested.Valid() {
		request.DownloadAction = requested
	}
	result, err := h.config.Commander.Add(ctx, request)
	switch {
	case err != nil:
		h.config.Logger.ErrorContext(ctx, "the nzb was not added", "release", name, "error", err)
		return "", name + ": the nzb was not added"
	case result.Status != api.AddAccepted:
		return "", name + ": " + result.Detail
	}
	return result.Grab.State.ID, ""
}

func releaseName(filename string) (string, string) {
	name := path.Base(strings.ReplaceAll(filename, `\`, "/"))
	if strings.EqualFold(path.Ext(name), nzbExtension) {
		name = name[:len(name)-len(nzbExtension)]
	}
	stem, rest, found := strings.Cut(name, passwordOpen)
	if !found || !strings.HasSuffix(rest, passwordClose) || strings.TrimSpace(stem) == "" {
		return strings.TrimSpace(name), ""
	}
	return strings.TrimSpace(stem), strings.TrimSuffix(rest, passwordClose)
}

func inspect(content []byte) (int64, error) {
	decoder := xml.NewDecoder(bytes.NewReader(content))
	decoder.CharsetReader = charset.NewReaderLabel
	var size int64
	rooted, segments := false, 0
	for {
		token, stop := decoder.Token()
		if stop != nil {
			return concluded(stop, rooted, segments, size)
		}
		element, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if !rooted {
			if element.Name.Local != "nzb" {
				return 0, errors.New("not an nzb document")
			}
			rooted = true
		}
		if element.Name.Local == "segment" {
			segments++
			size += segmentBytes(element)
		}
	}
}

func concluded(stop error, rooted bool, segments int, size int64) (int64, error) {
	switch {
	case !rooted:
		return 0, errors.New("not an nzb document")
	case errors.Is(stop, io.EOF) && segments == 0:
		return 0, errors.New("the nzb has no segments")
	}
	return size, nil
}

func segmentBytes(element xml.StartElement) int64 {
	for _, attribute := range element.Attr {
		if attribute.Name.Local != "bytes" {
			continue
		}
		if value, err := strconv.ParseInt(attribute.Value, decimal, int64Bits); err == nil && value > 0 {
			return value
		}
	}
	return 0
}
