package parser

import (
	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/pkg/storage"
)

type Verdict uint8

const (
	VerdictNone Verdict = iota
	VerdictArticlesMissing
	VerdictSegmentsMissing
)

func (v Verdict) String() string {
	switch v {
	case VerdictArticlesMissing:
		return "articles_missing"
	case VerdictSegmentsMissing:
		return "segments_missing"
	case VerdictNone:
		return "none"
	}
	return "none"
}

type Outcome struct {
	Verdict Verdict
	Rule    string
	units   []proof
}

func (o Outcome) MarshalZerologObject(e *zerolog.Event) {
	e.Stringer("verdict", o.Verdict).Str("rule", o.Rule)
	if len(o.units) > 0 {
		e.Array("units", proofUnits(o.units))
	}
}

func outcomeOf(p proof) Outcome {
	return Outcome{Verdict: p.verdict, Rule: p.rule, units: p.units}
}

type Parsed struct {
	NZB      *storage.NZB
	Groups   map[string]*FileGroup
	Outcome  Outcome
	withheld string
}

func (p *Parsed) WithoutVerdict() *Parsed {
	kept := *p
	kept.Outcome = Outcome{}
	return &kept
}
