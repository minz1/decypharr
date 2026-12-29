package parser

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"uuid"

	"github.com/rs/zerolog"
	"github.com/sourcegraph/conc/iter"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

const (
	// defaultMaxSnippetSize is used for content-type detection via magic bytes.
	// TS sync-byte check at offset 188 is the deepest we go, so 512 bytes is ample.
	defaultMaxSnippetSize = 512
	// metadataOnly requests the yEnc header (name/size/offsets) without any
	// decoded payload — the connection is drained and returned to the pool.
	metadataOnly = 0
	rulePanic    = "the parser panicked"
)

// NZBParser identifies and processes files in NZB manifests.
type NZBParser struct {
	logger        zerolog.Logger
	source        ArticleSource
	maxConcurrent int // Max concurrent connections
	fileFilter    func(name string, size int64) error
}

// NewParser creates an NZB parser with a connection manager.
func NewParser(manager *nntp.Client, maxConcurrent int, logger zerolog.Logger) *NZBParser {
	return NewParserWithSource(
		NewArticleBroker(manager, maxConcurrent, defaultArticleBodyCacheBytes),
		maxConcurrent,
		logger,
	)
}

// NewParserWithSource creates a parser with an explicit article source.
func NewParserWithSource(source ArticleSource, maxConcurrent int, logger zerolog.Logger) *NZBParser {
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	return &NZBParser{
		logger:        logger,
		source:        source,
		maxConcurrent: maxConcurrent,
	}
}

// WithFileFilter sets the check that decides which parsed files are kept
// (allowed extension, size limits, samples) and returns p. Without one every
// file is kept.
func (p *NZBParser) WithFileFilter(allowed func(name string, size int64) error) *NZBParser {
	p.fileFilter = allowed
	return p
}

// Metrics returns cumulative article observation metrics for this analyzer.
func (p *NZBParser) Metrics() ArticleMetrics {
	if p == nil || p.source == nil {
		return ArticleMetrics{}
	}
	return p.source.Metrics()
}

// FilterUnobserved returns message IDs whose availability has not already
// been proven by parser BODY or STAT observations.
func (p *NZBParser) FilterUnobserved(messageIDs []string) []string {
	if p == nil || p.source == nil || len(messageIDs) == 0 {
		return messageIDs
	}
	result := make([]string, 0, len(messageIDs))
	for _, messageID := range messageIDs {
		if !p.source.IsAvailable(messageID) {
			result = append(result, messageID)
		}
	}
	return result
}

// recoverPanic converts a panic in fn into an error so one malformed NZB
// cannot crash the service.
func (p *NZBParser) recoverPanic(op, name string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			p.logger.Error().Interface("panic", r).Str("name", name).Msgf("Panic recovered in %s", op)
			err = fmt.Errorf("%s panic: %v", op, r)
		}
	}()
	return fn()
}

// Parse decodes an NZB, groups its files and probes content availability.
// Groups are returned even when the probe fails so callers can identify the
// dead post.
func (p *NZBParser) Parse(
	ctx context.Context,
	filename string,
	content []byte,
) (*Parsed, error) {
	ctx = withSlots(ctx, p.maxConcurrent)
	var parsed Parsed
	verdict := withheld(rulePanic, "nzb")
	err := p.recoverPanic("parse", filename, func() error {
		var parseErr error
		verdict, parseErr = p.parse(ctx, filename, content, &parsed)
		return parseErr
	})
	if err != nil {
		parsed.Outcome = outcomeOf(verdict)
	}
	return &parsed, parsed.explain(verdict, err)
}

func (p *NZBParser) parse(
	ctx context.Context,
	filename string,
	content []byte,
	parsed *Parsed,
) (proof, error) {
	raw, err := manifest.Decode(bytes.NewReader(content))
	if err != nil {
		return withheld("unreadable NZB", "nzb"), fmt.Errorf("failed to parse NZB content: %w", err)
	}

	name, namePassword := manifest.SplitPassword(filename)
	parsed.passwords = passwordCandidates(raw.Passwords, namePassword)

	// Create base NZB structure
	nzb := &storage.NZB{
		ID:       uuid.New().String(),
		Files:    []storage.NZBFile{},
		Status:   "parsed",
		Name:     determineNZBName(name, raw.Metadata),
		Title:    raw.Metadata["title"],
		Password: firstPassword(parsed.passwords),
	}
	if raw.NewestDate > 0 {
		nzb.DatePosted = time.Unix(int64(raw.NewestDate), 0)
	}
	// Group files by base Name and type
	fileGroups, found := p.groupFiles(ctx, raw.Files, nzb.Name)
	if ctx.Err() != nil {
		return withheld(
				"parse interrupted",
				"nzb",
			), fmt.Errorf(
				"parse interrupted while identifying files: %w",
				ctx.Err(),
			)
	}
	parsed.withheld, parsed.unread = found.withheld, found.unread
	p.screenGroups(fileGroups, nzb.Name)

	if len(fileGroups) == 0 {
		if !found.allMissing {
			return withheld("no file groups", "nzb"), fmt.Errorf("no valid file groups found in NZB")
		}
		return fold(ruleAllMissing, found.proofs...).unless(parsed.withheld),
			fmt.Errorf("%w: no sampled content article is available", customerror.ErrUsenetSegmentMissing)
	}

	parsed.Groups = fileGroups
	verdict, err := p.probeContentAvailability(ctx, fileGroups, p.source.Stat, parsed.withheld)
	if err != nil {
		return verdict, err
	}
	parsed.NZB = nzb
	return proof{}, nil
}

// Process extracts every file group of a parsed NZB into streamable files.
func (p *NZBParser) Process(
	ctx context.Context,
	parsed *Parsed,
) (*storage.NZB, Outcome, error) {
	ctx = withSlots(ctx, p.maxConcurrent)
	var result *storage.NZB
	verdict := withheld(rulePanic, "nzb")
	err := p.recoverPanic("process", parsed.NZB.Name, func() error {
		var processErr error
		result, verdict, processErr = p.process(ctx, parsed)
		return processErr
	})
	if err != nil {
		verdict = verdict.unless(parsed.withheld)
		return result, outcomeOf(verdict), parsed.explain(verdict, err)
	}
	return result, Outcome{}, nil
}

func (p *NZBParser) process(
	ctx context.Context,
	parsed *Parsed,
) (*storage.NZB, proof, error) {
	nzb, groups := parsed.NZB, parsed.Groups
	files, verdict, err := p.processFileGroups(ctx, groups, parsed.passwords)
	if err != nil {
		return nil, verdict, err
	}

	if len(files) == 0 {
		return nil, withheld("no files", "nzb"), fmt.Errorf("no valid files found in NZB")
	}

	hasOneFile := len(files) == 1 && !p.keepsPostedNames(groups)
	skippedFiles := 0
	var skippedErr error
	for _, file := range files {
		if hasOneFile {
			file.Name = soleOutputName(nzb.Name, filepath.Ext(file.Name))
		}
		if refused, refusedErr := p.refusalOf(file.Name, file.Size); refused != refusalNone {
			skippedFiles++
			skippedErr = refusedErr
			continue
		}
		nzb.TotalSize += file.Size
		file.NzbID = nzb.ID
		nzb.Files = append(nzb.Files, file)
	}
	if skippedFiles > 0 {
		p.logger.Info().
			Err(skippedErr).
			Int("skipped_files", skippedFiles).
			Str("nzb", nzb.Name).
			Msg("Some files were skipped due to size or extension restrictions")
	}
	if len(nzb.Files) == 0 {
		return nil, verdict,
			fmt.Errorf("all files were skipped due to size or extension restrictions(error %w)", skippedErr)
	}
	return nzb, proof{}, nil
}

func (p *NZBParser) keepsPostedNames(groups map[string]*FileGroup) bool {
	for _, group := range groups {
		if group.refused != refusalNone || len(groups) > 1 && p.isSampleArchive(group) {
			return true
		}
	}
	return false
}

type groupResult struct {
	files  []*storage.NZBFile
	proof  proof
	err    error
	sample bool
	proven bool
}

func (p *NZBParser) withoutDeadSamples(results []groupResult) []groupResult {
	kept := make([]groupResult, 0, len(results))
	counts := false
	for _, result := range results {
		if result.sample && result.proven {
			continue
		}
		kept = append(kept, result)
		counts = counts || result.err != nil || result.proof.rule != "" || p.holdsOutput(result)
	}
	if !counts {
		return results
	}
	return kept
}

func (p *NZBParser) holdsOutput(result groupResult) bool {
	return result.err == nil && slices.ContainsFunc(result.files, p.allowsOutput)
}

func (p *NZBParser) processFileGroups(
	ctx context.Context,
	groups map[string]*FileGroup,
	passwords []string,
) ([]storage.NZBFile, proof, error) {
	fileGroups := make([]*FileGroup, 0, len(groups))
	for _, group := range groups {
		if group.refused != refusalNone {
			p.logger.Info().Stringer("reason", group.refused).Str("group", group.BaseName).
				Msg("Skipped a file group the file filter refuses by name")
			continue
		}
		if len(group.Files) > 0 {
			scratch := *group
			fileGroups = append(fileGroups, &scratch)
		}
	}
	sortFileGroups(fileGroups)

	mapper := iter.Mapper[*FileGroup, groupResult]{MaxGoroutines: p.maxConcurrent}
	results := mapper.Map(fileGroups, func(group **FileGroup) groupResult {
		return p.processJoinedGroup(ctx, *group, passwords)
	})

	var files []storage.NZBFile
	var failures []groupResult
	var lost []proof
	var doubt string
	for _, result := range p.withoutDeadSamples(results) {
		if result.sample && p.holdsOutput(result) {
			doubt = "an archive with a sample name holds an allowed file"
		}
		if result.err != nil {
			failures = append(failures, result)
			continue
		}
		if result.proof.rule != "" {
			lost = append(lost, result.proof)
		}
		for _, file := range result.files {
			files = append(files, *file)
		}
	}
	if len(failures) > 0 {
		verdict, err := joinFailures(failures, len(fileGroups))
		return nil, verdict.unless(doubt), err
	}
	if len(lost) == 0 {
		return files, withheld("every output is refused", "nzb"), nil
	}
	return files, fold("every allowed file is in an archive that cannot be streamed", lost...), nil
}

func joinFailures(failures []groupResult, groups int) (proof, error) {
	seen := make(map[string]bool)
	var causes []error
	proofs := make([]proof, 0, len(failures))
	for _, failure := range failures {
		proofs = append(proofs, failure.proof)
		if !seen[failure.err.Error()] {
			seen[failure.err.Error()] = true
			causes = append(causes, failure.err)
		}
	}
	return fold(
			"every failed file group is proven",
			proofs...), fmt.Errorf(
			"%d of %d file groups failed: %w",
			len(failures),
			groups,
			errors.Join(causes...),
		)
}

func (p *NZBParser) processJoinedGroup(ctx context.Context, group *FileGroup, passwords []string) groupResult {
	files, verdict, err := p.processFileGroup(ctx, group, passwords)
	sample := p.isSampleArchive(group)
	if err == nil && verdict.rule == "" {
		return groupResult{files: files, sample: sample}
	}
	if err != nil {
		p.logger.Warn().Err(err).Str("group", group.BaseName).Msg("Failed to process file group")
	}
	if group.Type == storage.NZBFileTypeZip && len(group.Files) > 1 {
		verdict = verdict.unless("a ZIP posted in several files")
	}
	doubt := cmp.Or(group.doubt, p.nameDoubt(joinedGroupNames{group}, group.BaseName))
	return groupResult{
		files: files, proof: verdict.unless(doubt), err: err,
		sample: sample, proven: verdict.verdict != VerdictNone,
	}
}

func (p *NZBParser) processFileGroup(
	ctx context.Context,
	group *FileGroup,
	passwords []string,
) ([]*storage.NZBFile, proof, error) {
	if verdict, err := p.enrichGroupWithFileInfo(ctx, group); err != nil {
		return nil, verdict, err
	}
	switch group.Type {
	case storage.NZBFileTypeMedia:
		file, verdict, err := p.processMediaFile(group, firstPassword(passwords))
		if err != nil {
			return nil, verdict, err
		}
		return []*storage.NZBFile{file}, proof{}, nil
	case storage.NZBFileTypeRar, storage.NZBFileTypeSevenZip, storage.NZBFileTypeZip:
		return p.processArchive(ctx, group, passwords)
	case storage.NZBFileTypeIgnore, storage.NZBFileTypeUnknown:
	}
	return nil, withheld("unsupported file type", group.BaseName),
		fmt.Errorf("unsupported file type: %v", group.Type)
}

func (p *NZBParser) enrichGroupWithFileInfo(ctx context.Context, group *FileGroup) (proof, error) {
	sortGroupFiles(group)
	reference := slices.MaxFunc(group.Files, func(a, b manifest.File) int {
		return len(a.Segments) - len(b.Segments)
	})
	if len(reference.Segments) == 0 {
		return withheld("file without segments", group.BaseName),
			fmt.Errorf("no segments in the reference file of group %s", group.BaseName)
	}
	last := group.Files[len(group.Files)-1]
	fetch := filesToSize(group.Files, reference, last)
	headers, verdict, err := p.fetchHeaders(ctx, fetch)
	if err != nil {
		return verdict, err
	}
	for i, file := range fetch {
		p.recordFileMetadata(group, file, headers[i])
	}

	header := headers[0]
	if header.Name != "" && group.Type == storage.NZBFileTypeMedia {
		if name := utils.RemoveInvalidChars(header.Name); name != "" {
			group.ActualFilename = name
		}
	}
	lastFileSize := header.Size
	lastKey := fileMetaKey(last)
	if i := slices.IndexFunc(fetch, func(f manifest.File) bool { return fileMetaKey(f) == lastKey }); i > 0 {
		lastFileSize = headers[i].Size
	}
	group.metadata = &fileAnalysisResult{
		fileSize:     header.Size,
		lastFileSize: lastFileSize,
		segmentSize:  decodedPartSize(header),
		lastFileKey:  lastKey,
	}
	return proof{}, nil
}

func filesToSize(files []manifest.File, reference, last manifest.File) []manifest.File {
	fetch := []manifest.File{reference}
	for _, file := range files {
		key := fileMetaKey(file)
		if key == fileMetaKey(reference) {
			continue
		}
		if key == fileMetaKey(last) || len(file.Segments) != len(reference.Segments) {
			fetch = append(fetch, file)
		}
	}
	return fetch
}

func (p *NZBParser) fetchHeaders(
	ctx context.Context,
	files []manifest.File,
) ([]*nntp.YencMetadata, proof, error) {
	headers := make([]*nntp.YencMetadata, len(files))
	var first sync.Once
	var failed groupResult
	fetches := boundedPool(ctx, p.maxConcurrent)
	for i, file := range files {
		fetches.Go(func(ctx context.Context) error {
			walk, err := fetchFileHeader(ctx, p.source, file)
			if err != nil {
				err = fmt.Errorf("fetch header of %q: %w", file.Filename, err)
				first.Do(func() { failed = groupResult{proof: walk.proof, err: err} })
				return err
			}
			headers[i] = walk.meta
			return nil
		})
	}
	if err := fetches.Wait(); err != nil {
		return nil, failed.proof, cmp.Or(failed.err, err)
	}
	return headers, proof{}, nil
}

func (p *NZBParser) recordFileMetadata(group *FileGroup, file manifest.File, data *nntp.YencMetadata) {
	if group == nil || data == nil {
		return
	}
	observed := filePartMeta{
		fileSize:    data.Size,
		segmentSize: decodedPartSize(data),
		partNumber:  data.Part,
		partBegin:   data.Begin,
	}
	group.mergeFileMeta(fileMetaKey(file), observed.overwrite)
}

// Process regular media files.
func (p *NZBParser) processMediaFile(group *FileGroup, password string) (*storage.NZBFile, proof, error) {
	unusable := withheld("unusable media group", group.BaseName)
	if len(group.Files) == 0 {
		return nil, unusable, fmt.Errorf("media group has no files")
	}

	// Sort files for consistent ordering
	sort.Slice(group.Files, func(i, j int) bool {
		return group.Files[i].Number < group.Files[j].Number
	})

	// Determine extension
	ext := determineExtension(group)
	if ext == "" {
		ext = filepath.Ext(group.ActualFilename)
	}
	if ext == "" {
		return nil, unusable, fmt.Errorf("media group has no extension (file %q, yEnc name %q)",
			group.Files[0].Filename, group.ActualFilename)
	}

	name := group.BaseName + ext

	file := &storage.NZBFile{
		Name:     name,
		Groups:   slices.Sorted(maps.Keys(group.Groups)),
		Segments: []storage.NZBSegment{},
		Password: password,
		FileType: group.Type,
	}

	currentOffset := int64(0)
	for index, nzbFile := range group.Files {
		if len(nzbFile.Segments) == 0 {
			continue
		}
		totalSize, segments, holes, err := getNZBSegments(index, nzbFile, group)
		if err != nil {
			return nil, holesProof(group, nzbFile, holes), err
		}
		// getNZBSegments describes offsets within one raw posted file. A
		// logical media group can concatenate multiple posted files, so rebase
		// the logical output offsets for each appended file.
		for i := range segments {
			segments[i].StartOffset += currentOffset
			segments[i].EndOffset += currentOffset
		}
		file.Segments = append(file.Segments, segments...)
		currentOffset += totalSize
	}
	file.Size = currentOffset
	return file, proof{}, nil
}

func holesProof(group *FileGroup, file manifest.File, holes bool) proof {
	switch {
	case !holes:
		return withheld("unusable segments", file.Filename)
	case slices.ContainsFunc(group.Files, mergedNumbering):
		return withheld(ruleAmbiguous, file.Filename)
	}
	return proven(VerdictSegmentsMissing, "segment numbers are missing from the NZB", file.Filename)
}

func determineNZBName(filename string, meta map[string]string) string {
	// Prefer filename if it exists
	if filename != "" {
		filename = strings.TrimSuffix(filename, filepath.Ext(filename))
	} else if name := meta["Name"]; name != "" {
		filename = name
	} else if title := meta["title"]; title != "" {
		filename = title
	}
	return utils.RemoveInvalidChars(filename)
}

func determineExtension(group *FileGroup) string {
	// Try to determine extension from filenames
	for _, file := range group.Files {
		ext := filepath.Ext(file.Filename)
		if ext != "" {
			return ext
		}
	}
	return ""
}

func passwordCandidates(meta []string, inName string) []string {
	exact := manifest.Passwords(append(slices.Clone(meta), inName)...)
	if len(exact) == 0 {
		return nil
	}
	out := slices.Clone(exact)
	for _, password := range exact {
		if trimmed := strings.TrimSpace(password); trimmed != "" && !slices.Contains(out, trimmed) {
			out = append(out, trimmed)
		}
	}
	return out
}
