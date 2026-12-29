package parser

import (
	"errors"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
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
