// Package strm builds and verifies the identity-based stream URLs written
// into .strm files:
//
//	{base}/stream/{itemID}/{fileID}/{displayName}?s={sig}
//
// The item ID is a library item's ID: the infohash of a torrent, the grab ID
// of an NZB. It and the per-file ID survive renames, folder-naming changes,
// repairs, and provider migrations; the display name is cosmetic and ignored
// by the resolver.
package strm

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/utils"
)

// Sign returns the URL signature for a file: hex(hmac-sha256(secret, itemID+"/"+fileID)).
func Sign(secret, itemID, fileID string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(itemID + "/" + fileID))
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify reports whether sig is the valid signature for itemID/fileID.
func Verify(secret, itemID, fileID, sig string) bool {
	return hmac.Equal([]byte(Sign(secret, itemID, fileID)), []byte(sig))
}

// BaseURL returns the externally reachable server base, read live from
// config: AppURL when set, otherwise the bind address and port. URLBase is
// appended unless already present.
func BaseURL(cfg *config.Config) string {
	base := strings.TrimSuffix(cfg.AppURL, "/")
	if base == "" {
		host := cfg.BindAddress
		if host == "" || host == "0.0.0.0" {
			host = "localhost"
		}
		base = "http://" + net.JoinHostPort(host, cfg.Port)
	}
	if ub := strings.Trim(cfg.URLBase, "/"); ub != "" && !strings.HasSuffix(base, "/"+ub) {
		base += "/" + ub
	}
	return base
}

// FileURL builds the canonical, signed stream URL for one file.
func FileURL(base, secret, itemID, fileID, displayName string) string {
	return fmt.Sprintf("%s%s%s/%s/%s?s=%s",
		base, Route, itemID, fileID, url.PathEscape(displayName), Sign(secret, itemID, fileID))
}

const Route = "/stream/"

type Identity struct {
	ItemID string
	FileID string
}

// ParseURL extracts the identity from a canonical stream URL. It returns
// ok=false for anything else (legacy WebDAV URLs, other text), keyed on the
// /stream/{itemID}/{fileID}/{name} path shape: a hex file ID behind an
// infohash (torrent) or a grab ID (NZB). The shape alone does not say whose
// server the URL names; Owned does.
func ParseURL(raw string) (Identity, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return Identity{}, false
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i+3 < len(segs); i++ {
		if segs[i] == "stream" && isItemID(segs[i+1]) && isHex(segs[i+2]) {
			return Identity{ItemID: segs[i+1], FileID: segs[i+2]}, true
		}
	}
	return Identity{}, false
}

func Owned(base, raw string) (Identity, bool) {
	named, ok := ParseURL(raw)
	if !ok || base == "" {
		return Identity{}, false
	}
	return named, strings.HasPrefix(strings.TrimSpace(raw), base+Route+named.ItemID+"/"+named.FileID+"/")
}

// minIdentifierLen is the shortest hex identifier (a file ID) a URL carries.
const minIdentifierLen = 16

const maxItemIDLen = 128

func isItemID(s string) bool {
	if len(s) < minIdentifierLen || len(s) > maxItemIDLen {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && r != '-' {
			return false
		}
	}
	return true
}

func isHex(s string) bool {
	if len(s) < minIdentifierLen {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

// FileName maps a media file name to its .strm name. By default the media
// extension is replaced (Movie.mkv -> Movie.strm); keepExt appends instead.
func FileName(mediaName string, keepExt bool) string {
	if keepExt {
		return mediaName + ".strm"
	}
	return utils.RemoveExtension(mediaName) + ".strm"
}

// IsSidecar reports whether name has a sidecar extension: a small companion
// file players read from disk next to the .strm (a .strm cannot deliver it).
func IsSidecar(name string) bool {
	ext := filepath.Ext(name)
	if ext == "" {
		return false
	}
	switch strings.ToLower(ext[1:]) {
	case "srt", "ass", "ssa", "sub", "idx", "vtt", "smi", "sup", "nfo":
		return true
	default:
		return false
	}
}
