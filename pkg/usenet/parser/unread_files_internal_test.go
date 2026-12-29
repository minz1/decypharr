package parser

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

func TestAnOutageWhileIdentifyingFilesIsNamed(t *testing.T) {
	t.Parallel()
	nzb := []byte(`<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">` +
		`<file poster="p" date="1" subject="&quot;0a1b2c3d&quot; yEnc (1/1)"><groups><group>a.b</group></groups>` +
		`<segments><segment bytes="5" number="1">a@gate</segment></segments></file></nzb>`)
	for reply, transient := range map[string]bool{
		"503 try later":       true,
		"400 going down":      true,
		"430 no such article": false,
		"502 denied":          false,
	} {
		t.Run(reply, func(t *testing.T) {
			t.Parallel()
			client := wireServing(t, nntpd.Config{Reply: replying("BODY", reply)}, nil)
			p := NewParserWithSource(NewArticleBroker(client, 1, 1<<20), 1, zerolog.Nop())

			parsed, err := p.Parse(t.Context(), "release.nzb", nzb)

			if err == nil || nntp.IsTransientError(err) != transient {
				t.Fatalf("parse = %v, want transient %v", err, transient)
			}
			if transient && (!strings.HasPrefix(err.Error(), "no valid file groups found in NZB") ||
				parsed.Outcome.Verdict != VerdictNone) {
				t.Fatalf("parse = %v with %v, want the old text and no verdict", err, parsed.Outcome.Verdict)
			}
		})
	}
}

func TestAVerdictIsNotExplainedByUnreadFiles(t *testing.T) {
	t.Parallel()
	failure := errors.New("broken")
	p := &Parsed{unread: nntp.NewConnectionError(errors.New("reset"))}
	if got := p.explain(proven(VerdictArchiveBroken, "r", "u"), failure); !errors.Is(failure, got) {
		t.Fatalf("explained a proven failure as %v", got)
	}
	if got := p.explain(withheld("r", "u"), failure); !nntp.IsTransientError(got) || !errors.Is(got, failure) {
		t.Fatalf("explained an unproven failure as %v, want both errors", got)
	}
}

type unprovenSource struct{ scriptSource }

func (s unprovenSource) Header(ctx context.Context, id string, limit int) (*nntp.YencMetadata, nntp.Answer, error) {
	metadata, answer, err := s.scriptSource.Header(ctx, id, limit)
	return metadata, answer, nntp.UnprovenAsTransient(answer, err)
}

func TestAnUncheckedArticleIsNotHiddenByALaterAnswer(t *testing.T) {
	t.Parallel()
	unchecked := bare430()
	rejected := &nntp.Error{Type: nntp.ErrorTypePermissionDenied, Code: 502, Message: "denied"}
	broken := &nntp.Error{Type: nntp.ErrorTypeYencDecode, Message: "bad crc"}
	for name, tc := range map[string]struct {
		first, later error
		verdict      Verdict
		transient    bool
	}{
		"unproven then proven":   {unchecked, proven430(), VerdictNone, true},
		"unproven then corrupt":  {unchecked, broken, VerdictNone, true},
		"unproven then rejected": {unchecked, rejected, VerdictNone, true},
		"proven then unproven":   {proven430(), unchecked, VerdictNone, true},
		"all proven":             {proven430(), proven430(), VerdictArticlesMissing, false},
		"corrupt then proven":    {broken, proven430(), VerdictNone, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			source := unprovenSource{scriptSource{tb: t, header: func(id string) (*nntp.YencMetadata, error) {
				if id == "a@x" {
					return nil, tc.first
				}
				return nil, tc.later
			}}}
			file := manifest.File{Filename: "a.mkv", Segments: segs("a@x", "b@x")}

			walk, err := fetchFileHeaderPrefix(t.Context(), source, file, metadataOnly)

			if walk.proof.verdict != tc.verdict || nntp.IsTransientError(err) != tc.transient {
				t.Fatalf("walk = %v with %v, want %v, transient %v", walk.proof.verdict, err, tc.verdict, tc.transient)
			}
			if !errors.Is(err, tc.later) {
				t.Fatalf("error %v lost the last answer %v", err, tc.later)
			}
			nzb := []byte(nzbOf(fileXML(1, 1, "0a1b2c3d", "1:a@x", "2:b@x")))
			parsed, parseErr := NewParserWithSource(source, 1, zerolog.Nop()).Parse(t.Context(), "release.nzb", nzb)
			if parsed.Outcome.Verdict != tc.verdict || nntp.IsTransientError(parseErr) != tc.transient {
				t.Fatalf("parse = %v with %v, want %v, transient %v",
					parsed.Outcome.Verdict, parseErr, tc.verdict, tc.transient)
			}
		})
	}
}

func TestParseRecordsTheNewestPostDate(t *testing.T) {
	t.Parallel()
	source := scriptSource{tb: t, header: func(string) (*nntp.YencMetadata, error) {
		return &nntp.YencMetadata{Name: "a.mkv", Size: 10, Begin: 1, End: 10, Part: 1}, nil
	}}
	older, newer := fileXML(1, 2, "a.mkv", "1:a@x"), fileXML(2, 2, "b.mkv", "1:b@x")
	nzb := []byte(nzbOf(older, strings.Replace(newer, `date="1"`, `date="1700000000"`, 1)))

	parsed, err := NewParserWithSource(source, 1, zerolog.Nop()).Parse(t.Context(), "release.nzb", nzb)

	if err != nil || !parsed.NZB.DatePosted.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("parse = %+v, %v; want the newest file's date", parsed.NZB, err)
	}
}
