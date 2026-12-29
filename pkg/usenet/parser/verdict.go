package parser

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

type ContentMissingError struct{ Err error }

func (e *ContentMissingError) Error() string { return e.Err.Error() }

func (e *ContentMissingError) Unwrap() error { return e.Err }

type SegmentHolesError struct {
	File                    string
	Present, Span, Repeated int
}

func (e *SegmentHolesError) Error() string {
	return fmt.Sprintf("file %q segment numbers are not contiguous: %d of %d numbers present, %d repeated",
		e.File, e.Present, e.Span, e.Repeated)
}

type proofWithheldError struct{ err error }

func (e *proofWithheldError) Error() string { return e.err.Error() }

func (e *proofWithheldError) Unwrap() error { return e.err }

type Verdict uint8

const (
	VerdictNone Verdict = iota
	VerdictArticlesMissing
	VerdictSegmentsMissing
)

type verdictNode interface {
	verdict() (Verdict, error)
}

func (e *ContentMissingError) verdict() (Verdict, error) { return VerdictArticlesMissing, e }

func (e *SegmentHolesError) verdict() (Verdict, error) { return VerdictSegmentsMissing, e }

func (e *proofWithheldError) verdict() (Verdict, error) { return VerdictNone, e }

func VerdictOf(err error) Verdict {
	if node, ok := err.(verdictNode); ok {
		if verdict, self := node.verdict(); any(self) == any(err) {
			return verdict
		}
		return VerdictNone
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		return joinedVerdict(joined.Unwrap())
	}
	if wrapper, ok := err.(interface{ Unwrap() error }); ok {
		return VerdictOf(wrapper.Unwrap())
	}
	return VerdictNone
}

func joinedVerdict(children []error) Verdict {
	verdict := VerdictNone
	for i, child := range children {
		got := VerdictOf(child)
		if got == VerdictNone || (i > 0 && got != verdict) {
			return VerdictNone
		}
		verdict = got
	}
	return verdict
}

type probeArticle struct {
	file    manifest.File
	segment manifest.Segment
}

func probeArticles(group *FileGroup) []probeArticle {
	if group.Type == storage.NZBFileTypeZip {
		sortGroupFiles(group)
	}
	first := probeArticle{file: group.Files[0], segment: group.Files[0].Segments[0]}
	if group.Type != storage.NZBFileTypeZip {
		return []probeArticle{first}
	}
	lastFile := group.Files[len(group.Files)-1]
	tail := slices.MaxFunc(
		lastFile.Segments,
		func(a, b manifest.Segment) int { return cmp.Compare(a.Number, b.Number) },
	)
	return []probeArticle{first, {file: lastFile, segment: tail}}
}

func ambiguousNumbering(file manifest.File) bool {
	return file.Rewritten || hasRepeatedNumbers(file.Segments)
}
