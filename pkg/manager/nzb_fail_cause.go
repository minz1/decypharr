package manager

import (
	"bytes"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/pkg/manager/grab"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
	"github.com/sirrobot01/decypharr/pkg/usenet/parser"
)

const nzbFreshnessWindow = 6 * time.Hour

func (m *Manager) parseFailCause(outcome parser.Outcome, content []byte) string {
	var cause string
	switch outcome.Verdict {
	case parser.VerdictArticlesMissing:
		cause = grab.CauseArticlesMissing
	case parser.VerdictSegmentsMissing:
		cause = grab.CauseSegmentsMissing
	case parser.VerdictArchiveEncrypted:
		return grab.CauseArchiveEncrypted
	case parser.VerdictArchiveUnsupported:
		return grab.CauseArchiveUnsupported
	case parser.VerdictArchiveBroken:
		return grab.CauseArchiveBroken
	case parser.VerdictNone:
		return ""
	}
	decoded, decodeErr := manifest.Decode(bytes.NewReader(content))
	if decodeErr != nil || len(decoded.Files) == 0 {
		return ""
	}
	for _, file := range decoded.Files {
		for _, segment := range file.Segments {
			if !postableMessageID(segment.MessageID) {
				return ""
			}
		}
	}
	newest := time.Unix(int64(decoded.NewestDate), 0)
	if m.clockNow().Sub(newest).Abs() < nzbFreshnessWindow {
		return ""
	}
	return cause
}

func nzbID(entry *storage.Entry) string {
	if placement := entry.GetActiveProvider(); placement != nil && placement.ID != "" {
		return placement.ID
	}
	return entry.InfoHash
}

func postableMessageID(id string) bool {
	if id == "" || strings.ContainsAny(id, "<>") {
		return false
	}
	if _, entity, found := strings.Cut(id, "&"); found && strings.Contains(entity, ";") {
		return false
	}
	for i := range len(id) {
		if id[i] <= 0x20 || id[i] == 0x7f {
			return false
		}
	}
	return true
}
