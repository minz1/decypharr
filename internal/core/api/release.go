package api

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/net/html/charset"

	"github.com/sirrobot01/decypharr/internal/core/grab"
)

const (
	MagnetPrefix = magnetScheme + ":"

	passwordOpen  = "{{"
	passwordClose = "}}"
	decimal       = 10
	int64Bits     = 64
)

var (
	ErrBadMagnet  = errors.New("the magnet link is invalid")
	ErrBadTorrent = errors.New("the torrent file is invalid")

	errOversizedNZB = errors.New("the nzb claims an impossible size")
)

func (r AddRequest) WithMagnet(uri string, stripTrackers bool) (AddRequest, error) {
	magnet, err := metainfo.ParseMagnetUri(uri)
	if err != nil {
		return AddRequest{}, ErrBadMagnet
	}
	if stripTrackers {
		magnet.Trackers = nil
		uri = magnet.String()
	}
	r.Protocol, r.InfoHash, r.Magnet = grab.ProtocolTorrent, magnet.InfoHash.HexString(), uri
	r.ReleaseName = strings.TrimSpace(magnet.DisplayName)
	if r.ReleaseName == "" {
		r.ReleaseName = r.InfoHash
	}
	return r, nil
}

func (r AddRequest) WithTorrentUpload(filename string, content []byte, stripTrackers bool) (AddRequest, error) {
	name := path.Base(filename)
	if strings.EqualFold(path.Ext(name), torrentExtension) {
		name = name[:len(name)-len(torrentExtension)]
	}
	if text := strings.TrimSpace(string(content)); strings.HasPrefix(text, MagnetPrefix) {
		first, _, _ := strings.Cut(text, "\n")
		return r.WithMagnet(strings.TrimSpace(first), stripTrackers)
	}
	return r.WithTorrent(name, content, stripTrackers)
}

func (r AddRequest) WithTorrent(name string, content []byte, stripTrackers bool) (AddRequest, error) {
	meta, info, err := parseTorrent(content)
	if err != nil {
		return AddRequest{}, ErrBadTorrent
	}
	if stripTrackers {
		meta.Announce, meta.AnnounceList = "", nil
		var rewritten bytes.Buffer
		if err = meta.Write(&rewritten); err != nil {
			return AddRequest{}, ErrBadTorrent
		}
		content = rewritten.Bytes()
	}
	hash := meta.HashInfoBytes()
	r.Protocol, r.InfoHash, r.Source = grab.ProtocolTorrent, hash.HexString(), content
	r.Magnet = metainfo.Magnet{
		InfoHash: hash, DisplayName: info.BestName(), Trackers: slices.Concat(meta.UpvertedAnnounceList()...),
	}.String()
	r.Size = info.TotalLength()
	r.ReleaseName = strings.TrimSpace(name)
	if r.ReleaseName == "" {
		r.ReleaseName = strings.TrimSpace(info.BestName())
	}
	return r, nil
}

func parseTorrent(content []byte) (*metainfo.MetaInfo, metainfo.Info, error) {
	meta, err := metainfo.Load(bytes.NewReader(content))
	if err != nil {
		return nil, metainfo.Info{}, err
	}
	info, err := meta.UnmarshalInfo()
	if err != nil {
		return nil, metainfo.Info{}, err
	}
	if !info.HasV1() {
		return nil, metainfo.Info{}, errors.New("not a v1 torrent")
	}
	return meta, info, nil
}

func (r AddRequest) WithNZB(filename string, content []byte) (AddRequest, error) {
	size, err := nzbSize(content)
	if err != nil {
		return AddRequest{}, err
	}
	name, password := nzbName(filename)
	r.Protocol, r.ReleaseName, r.Source, r.Size = grab.ProtocolNZB, name, content, size
	if r.Password == "" {
		r.Password = password
	}
	return r, nil
}

func nzbName(filename string) (string, string) {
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

func nzbSize(content []byte) (int64, error) {
	decoder := xml.NewDecoder(bytes.NewReader(content))
	decoder.CharsetReader = charset.NewReaderLabel
	decoder.Strict = false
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
			held, err := segmentBytes(element)
			if err != nil || held > math.MaxInt64-size {
				return 0, errOversizedNZB
			}
			size += held
		}
	}
}

func concluded(stop error, rooted bool, segments int, size int64) (int64, error) {
	switch {
	case !rooted:
		return 0, errors.New("not an nzb document")
	case !errors.Is(stop, io.EOF):
		return 0, fmt.Errorf("the nzb is damaged: %w", stop)
	case segments == 0:
		return 0, errors.New("the nzb has no segments")
	}
	return size, nil
}

func segmentBytes(element xml.StartElement) (int64, error) {
	for _, attribute := range element.Attr {
		if attribute.Name.Local != "bytes" {
			continue
		}
		value, err := strconv.ParseInt(attribute.Value, decimal, int64Bits)
		if errors.Is(err, strconv.ErrRange) && value > 0 {
			return 0, err
		}
		if err == nil && value > 0 {
			return value, nil
		}
	}
	return 0, nil
}
