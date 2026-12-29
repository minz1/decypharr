package parser

import (
	"context"
	"errors"
	"fmt"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

const maxCorruptHeaderProbes = 4

type walkResult struct {
	meta     *nntp.YencMetadata
	notFound bool
	proof    proof
}

// headerProbeOrder checks likely boundary/header parts first, then every
// remaining article. A not-found BODY response carries no article payload, so
// walking past missing parts costs round trips rather than release bandwidth.
func headerProbeOrder(count int) []int {
	if count <= 0 {
		return nil
	}
	priority := []int{0, count / 2, count - 1, 1}
	result := make([]int, 0, count)
	seen := make(map[int]struct{}, count)
	add := func(index int) {
		if index < 0 || index >= count {
			return
		}
		if _, ok := seen[index]; ok {
			return
		}
		seen[index] = struct{}{}
		result = append(result, index)
	}
	for _, index := range priority {
		add(index)
	}
	for index := range count {
		add(index)
	}
	return result
}

// fetchFileHeaderPrefix finds one usable article within a posted file. Definitive
// missing responses do not consume article bodies and therefore do not count
// against the corruption-probe ceiling. A decoded-but-corrupt response does
// consume bandwidth, so at most maxCorruptHeaderProbes are attempted.
func fetchFileHeaderPrefix(
	ctx context.Context,
	source ArticleSource,
	file manifest.File,
	maxSnippet int,
) (walkResult, error) {
	if len(file.Segments) == 0 {
		return walkResult{proof: withheld("file without segments", file.Filename)}, fmt.Errorf("file has no segments")
	}
	if source == nil {
		return walkResult{proof: withheld("no article source", file.Filename)}, fmt.Errorf("article source is nil")
	}

	result := walkResult{proof: proven(VerdictArticlesMissing, ruleAllMissing, file.Filename)}
	if ambiguousNumbering(file) {
		result.proof = result.proof.unless(ruleAmbiguous)
	}
	lastErr := errors.New("file has no fetchable segment")
	var transient error
	corruptProbes := 0
	for _, index := range headerProbeOrder(len(file.Segments)) {
		segment := file.Segments[index]
		if segment.MessageID == "" {
			lastErr = fmt.Errorf("segment %d has no message ID", segment.Number)
			result.notFound = false
			result.proof = result.proof.unless("a segment has no message ID")
			continue
		}

		metadata, answer, err := source.Header(ctx, segment.MessageID, maxSnippet)
		if answer.Kind() == nntp.AnswerFound && err == nil {
			return servedHeader(metadata, file.Filename)
		}
		lastErr = answerError(answer, err)
		if transient == nil && nntp.IsTransientError(lastErr) {
			transient = lastErr
		}
		result.notFound = false
		switch answer.Kind() {
		case nntp.AnswerMissing:
			result.notFound = true
		case nntp.AnswerNotFound:
			result.notFound = true
			result.proof = result.proof.unless(ruleUnproven)
		case nntp.AnswerCorrupt:
			result.proof = result.proof.unless("a header article is corrupt")
			corruptProbes++
		case nntp.AnswerNone, nntp.AnswerFailed, nntp.AnswerFound:
			return walkResult{proof: withheld("the header fetch failed", file.Filename)},
				besideTransient(lastErr, transient)
		}
		if corruptProbes >= maxCorruptHeaderProbes {
			break
		}
	}
	return result, besideTransient(lastErr, transient)
}

func besideTransient(err, transient error) error {
	if transient == nil || nntp.IsTransientError(err) {
		return err
	}
	return fmt.Errorf("%w (another article could not be checked: %w)", err, transient)
}

func servedHeader(metadata *nntp.YencMetadata, name string) (walkResult, error) {
	if metadata == nil {
		return walkResult{proof: withheld("a served header without yEnc metadata", name)},
			fmt.Errorf("segment header contained no yEnc metadata")
	}
	return walkResult{meta: metadata, proof: withheld("the file is served", name)}, nil
}

func fetchFileHeader(ctx context.Context, source ArticleSource, file manifest.File) (walkResult, error) {
	return fetchFileHeaderPrefix(ctx, source, file, metadataOnly)
}

// fetchSegmentData returns exactly the decoded bytes described by segment, and
// the size of the whole article.
func fetchSegmentData(
	ctx context.Context,
	source ArticleSource,
	segment storage.NZBSegment,
) ([]byte, int64, error) {
	body, err := source.Body(ctx, segment.MessageID)
	if err != nil {
		return nil, 0, err
	}

	start := segment.SegmentDataStart
	if start < 0 || start > int64(len(body)) {
		return nil, 0, fmt.Errorf("decoded segment starts at %d with only %d bytes", start, len(body))
	}
	end := int64(len(body))
	if segment.Bytes > 0 && start+segment.Bytes < end {
		end = start + segment.Bytes
	}
	if end <= start {
		return nil, 0, fmt.Errorf("decoded segment has no usable data")
	}
	return body[start:end:end], int64(len(body)), nil
}

func hasRepeatedNumbers(segments []manifest.Segment) bool {
	seen := make(map[int]struct{}, len(segments))
	for _, segment := range segments {
		if _, repeated := seen[segment.Number]; repeated {
			return true
		}
		seen[segment.Number] = struct{}{}
	}
	return false
}
