package parser

import (
	"github.com/rs/zerolog"
)

type proof struct {
	verdict Verdict
	rule    string
	unit    string
	units   []proof
}

func proven(verdict Verdict, rule, unit string) proof {
	return proof{verdict: verdict, rule: rule, unit: unit}
}

func withheld(rule, unit string) proof {
	return proof{verdict: VerdictNone, rule: rule, unit: unit}
}

func fold(rule string, proofs ...proof) proof {
	if len(proofs) == 0 {
		return withheld("no failed unit", "nzb")
	}
	folded := proof{verdict: proofs[0].verdict, rule: rule, unit: "nzb", units: proofs}
	for _, child := range proofs {
		if child.verdict == VerdictNone {
			folded.verdict, folded.rule = VerdictNone, child.rule
			return folded
		}
		if child.verdict != folded.verdict {
			folded.verdict, folded.rule = VerdictNone, "mixed"
		}
	}
	return folded
}

func (p proof) unless(reason string) proof {
	if reason != "" {
		p.verdict, p.rule = VerdictNone, reason
	}
	return p
}

func (p proof) MarshalZerologObject(e *zerolog.Event) {
	e.Str("unit", p.unit).Stringer("verdict", p.verdict).Str("rule", p.rule)
}

type proofUnits []proof

func (u proofUnits) MarshalZerologArray(a *zerolog.Array) {
	for _, unit := range u {
		a.Object(unit)
	}
}
