package manager

import (
	"bytes"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/pkg/manager/grab"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet"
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
	if m.freshPost(time.Unix(int64(decoded.NewestDate), 0)) {
		return ""
	}
	return cause
}

func (m *Manager) freshPost(posted time.Time) bool {
	return m.clockNow().Sub(posted).Abs() < nzbFreshnessWindow
}

func (m *Manager) releaseIsDead(g grab.Grab, err error) bool {
	if g.State.PackKey != "" || !g.Entry.IsNZB() || !usenet.ArticleMissing(err) {
		return false
	}
	header, headerErr := m.usenet.NZBStorage().GetNZBHeader(nzbID(g.Entry))
	if headerErr != nil {
		m.logger.Warn().Err(headerErr).Str("name", g.Entry.Name).Msg("Post date unknown; not blaming the release")
		return false
	}
	return !header.DatePosted.IsZero() && header.DatePosted.Unix() > 0 &&
		m.clockNow().Sub(header.DatePosted) >= nzbFreshnessWindow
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
