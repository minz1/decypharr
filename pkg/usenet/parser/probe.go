package parser

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

const (
	ruleAllMissing = "every article asked for is missing everywhere"
	ruleUnproven   = "an article is not proven missing everywhere"
	ruleAmbiguous  = "ambiguous segment numbers"
)

type statArticleFunc func(context.Context, string) (nntp.Answer, error)

type probeArticle struct {
	file    manifest.File
	segment manifest.Segment
}

type groupStat struct {
	available bool
	missing   []error
	proof     proof
}

func (p *NZBParser) probeContentAvailability(
	ctx context.Context,
	groups map[string]*FileGroup,
	stat statArticleFunc,
	reason string,
) (proof, error) {
	var missing []error
	var proofs, samples []proof
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		group := groups[name]
		if group == nil || group.refused != refusalNone || len(group.Files) == 0 || len(group.Files[0].Segments) == 0 {
			continue
		}
		if group.articleObserved {
			return proof{}, nil
		}
		result, err := statGroup(ctx, group, stat)
		if result.available || err != nil {
			return result.proof, err
		}
		if p.isSampleArchive(group) && result.proof.verdict == VerdictArticlesMissing {
			samples = append(samples, result.proof.unless(group.doubt))
		} else {
			proofs = append(proofs, result.proof.unless(group.doubt))
		}
		missing = append(missing, result.missing...)
	}

	if len(proofs) == 0 {
		proofs = samples
	}
	if len(proofs) == 0 {
		return withheld("nothing to probe", "nzb"), fmt.Errorf("no segments available to stat in NZB")
	}
	return fold(ruleAllMissing, proofs...).unless(reason), fmt.Errorf(
		"%w: no sampled content article is available: %w",
		customerror.ErrUsenetSegmentMissing,
		errors.Join(missing...),
	)
}

func statGroup(ctx context.Context, group *FileGroup, stat statArticleFunc) (groupStat, error) {
	result := groupStat{proof: proven(VerdictArticlesMissing, ruleAllMissing, group.BaseName)}
	for _, probe := range probeArticles(group) {
		if ambiguousNumbering(probe.file) {
			result.proof = result.proof.unless(ruleAmbiguous)
		}
		answer, err := stat(ctx, probe.segment.MessageID)
		if answer.Kind() == nntp.AnswerFound && err == nil {
			return groupStat{available: true}, nil
		}
		detail := statDetail(group, probe.segment, answerError(answer, err))
		switch answer.Kind() {
		case nntp.AnswerMissing:
		case nntp.AnswerNotFound:
			result.proof = result.proof.unless(ruleUnproven)
		case nntp.AnswerNone, nntp.AnswerFailed, nntp.AnswerFound, nntp.AnswerCorrupt:
			return groupStat{proof: withheld("the STAT probe failed", group.BaseName)}, detail
		}
		result.missing = append(result.missing, detail)
	}
	return result, nil
}

func answerError(answer nntp.Answer, err error) error {
	if err != nil {
		return err
	}
	return fmt.Errorf("no error came with the answer %v", answer)
}

func statDetail(group *FileGroup, segment manifest.Segment, err error) error {
	name := cmp.Or(group.ActualFilename, group.BaseName)
	return fmt.Errorf("failed to stat segment %s <%s>: %w", name, segment.MessageID, err)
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
	return file.Repeated || mergedNumbering(file)
}

func mergedNumbering(file manifest.File) bool {
	return file.Rewritten || hasRepeatedNumbers(file.Segments)
}
