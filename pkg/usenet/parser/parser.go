package parser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"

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

// fileAllowed applies the file filter.
func (p *NZBParser) fileAllowed(name string, size int64) error {
	if p.fileFilter == nil {
		return nil
	}
	return p.fileFilter(name, size)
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
	err := p.recoverPanic("parse", filename, func() error {
		var parseErr error
		parsed.NZB, parsed.Groups, parseErr = p.parse(ctx, filename, content)
		return parseErr
	})
	parsed.Outcome = outcomeOf(err)
	return &parsed, err
}

func (p *NZBParser) parse(
	ctx context.Context,
	filename string,
	content []byte,
) (*storage.NZB, map[string]*FileGroup, error) {
	raw, err := manifest.Decode(bytes.NewReader(content))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse NZB content: %w", err)
	}

	// Create base NZB structure
	nzb := &storage.NZB{
		ID:       uuid.New().String(),
		Files:    []storage.NZBFile{},
		Status:   "parsed",
		Name:     determineNZBName(filename, raw.Metadata),
		Title:    raw.Metadata["title"],
		Password: raw.Metadata["password"],
	}
	// Group files by base Name and type
	fileGroups, allMissing, doubt := p.groupFiles(ctx, raw.Files, nzb.Name)
	if ctx.Err() != nil {
		return nil, nil, fmt.Errorf("parse interrupted while identifying files: %w", ctx.Err())
	}
	for _, group := range fileGroups {
		if !p.proofNameAllowed(group, nzb.Name) {
			doubt = true
		}
	}
	for _, group := range fileGroups {
		group.proofDoubt = doubt
	}

	if len(fileGroups) == 0 {
		if allMissing {
			missing := fmt.Errorf(
				"%w: no sampled content article is available",
				customerror.ErrUsenetSegmentMissing,
			)
			if doubt {
				return nil, nil, &proofWithheldError{err: missing}
			}
			return nil, nil, &ContentMissingError{Err: missing}
		}
		return nil, nil, fmt.Errorf("no valid file groups found in NZB")
	}

	if probeErr := p.probeContentAvailability(ctx, fileGroups, p.source.Stat, doubt); probeErr != nil {
		return nil, fileGroups, probeErr
	}

	return nzb, fileGroups, nil
}

type statArticleFunc func(context.Context, string) (nntp.Answer, error)

// probeContentAvailability tries one representative article from each content
// group. Operational failures stop immediately; definitively missing articles
// are accumulated so another group can still prove the post is available.
func (p *NZBParser) probeContentAvailability(
	ctx context.Context,
	groups map[string]*FileGroup,
	stat statArticleFunc,
	doubt bool,
) error {
	groupNames := make([]string, 0, len(groups))
	for name := range groups {
		groupNames = append(groupNames, name)
	}
	sort.Strings(groupNames)

	var missing []error
	probed := 0
	proven := !doubt
	for _, name := range groupNames {
		group := groups[name]
		if group == nil || len(group.Files) == 0 || len(group.Files[0].Segments) == 0 {
			continue
		}
		if group.articleObserved {
			return nil
		}
		probed++
		result, err := statGroup(ctx, group, stat)
		if result.available || err != nil {
			return err
		}
		proven = proven && result.proven
		missing = append(missing, result.missing...)
	}

	if probed == 0 {
		return fmt.Errorf("no segments available to stat in NZB")
	}
	exhausted := fmt.Errorf(
		"%w: no sampled content article is available: %w",
		customerror.ErrUsenetSegmentMissing,
		errors.Join(missing...),
	)
	if !proven {
		return exhausted
	}
	return &ContentMissingError{Err: exhausted}
}

func statGroup(
	ctx context.Context,
	group *FileGroup,
	stat statArticleFunc,
) (groupStat, error) {
	result := groupStat{proven: true}
	for _, probe := range probeArticles(group) {
		if ambiguousNumbering(probe.file) {
			result.proven = false
		}
		_, err := stat(ctx, probe.segment.MessageID)
		if err == nil {
			return groupStat{available: true}, nil
		}
		detail := statDetail(group, probe.segment, err)
		if !nntp.IsArticleNotFoundError(err) {
			return groupStat{}, &proofWithheldError{err: detail}
		}
		if !nntp.IsNotFoundEverywhere(err) {
			result.proven = false
		}
		result.missing = append(result.missing, detail)
	}
	return result, nil
}

type groupStat struct {
	available bool
	missing   []error
	proven    bool
}

// Process extracts every file group of a parsed NZB into streamable files.
func (p *NZBParser) Process(
	ctx context.Context,
	parsed *Parsed,
) (*storage.NZB, Outcome, error) {
	ctx = withSlots(ctx, p.maxConcurrent)
	var result *storage.NZB
	err := p.recoverPanic("process", parsed.NZB.Name, func() error {
		var processErr error
		result, processErr = p.process(ctx, parsed.NZB, parsed.Groups)
		return processErr
	})
	if err != nil {
		for _, group := range parsed.Groups {
			if group != nil && group.proofDoubt {
				err = &proofWithheldError{err: err}
				break
			}
		}
	}
	return result, outcomeOf(err), err
}

func (p *NZBParser) process(
	ctx context.Context,
	nzb *storage.NZB,
	groups map[string]*FileGroup,
) (*storage.NZB, error) {
	// Parse each group (with deferred archive option)
	files, groupErr := p.processFileGroups(ctx, groups, nzb.Password)
	if groupErr != nil {
		return nil, groupErr
	}

	if len(files) == 0 {
		return nil, fmt.Errorf("no valid files found in NZB")
	}

	// Change file name if there's only one file
	hasOneFile := len(files) == 1
	skippedFiles := 0
	var skippedErr error
	// Calculate total Size
	for _, file := range files {
		if hasOneFile {
			file.Name = soleOutputName(nzb.Name, filepath.Ext(file.Name))
		}
		if validateFileAllowedErr := p.fileAllowed(file.Name, file.Size); validateFileAllowedErr != nil {
			skippedFiles++
			skippedErr = validateFileAllowedErr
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
		if skippedFiles > 0 {
			return nil, &proofWithheldError{
				err: fmt.Errorf("all files were skipped due to size or extension restrictions(error %w)", skippedErr),
			}
		}
		return nil, fmt.Errorf("no valid files found in NZB after processing")
	}
	return nzb, nil
}

func (p *NZBParser) processFileGroups(
	ctx context.Context,
	groups map[string]*FileGroup,
	password string,
) ([]storage.NZBFile, error) {
	fileGroups := make([]*FileGroup, 0, len(groups))
	for _, group := range groups {
		if len(group.Files) > 0 {
			scratch := *group
			fileGroups = append(fileGroups, &scratch)
		}
	}
	sortFileGroups(fileGroups)

	type groupResult struct {
		files []*storage.NZBFile
		err   error
	}
	mapper := iter.Mapper[*FileGroup, groupResult]{MaxGoroutines: p.maxConcurrent}
	results := mapper.Map(fileGroups, func(group **FileGroup) groupResult {
		files, err := p.processJoinedGroup(ctx, *group, password)
		return groupResult{files: files, err: err}
	})

	var files []storage.NZBFile
	var failures []error
	for _, result := range results {
		if result.err != nil {
			failures = append(failures, result.err)
			continue
		}
		for _, file := range result.files {
			files = append(files, *file)
		}
	}
	if len(failures) > 0 {
		return nil, joinGroupErrors(failures, len(fileGroups))
	}
	return files, nil
}

func joinGroupErrors(failures []error, groups int) error {
	seen := make(map[string]bool)
	var causes []error
	for _, err := range failures {
		if !seen[err.Error()] {
			seen[err.Error()] = true
			causes = append(causes, err)
		}
	}
	joined := fmt.Errorf("%d of %d file groups failed: %w", len(failures), groups, errors.Join(causes...))
	if len(failures) < groups || VerdictOf(errors.Join(failures...)) == VerdictNone {
		return &proofWithheldError{err: joined}
	}
	return joined
}

func (p *NZBParser) processJoinedGroup(
	ctx context.Context,
	group *FileGroup,
	password string,
) ([]*storage.NZBFile, error) {
	files, err := p.processFileGroup(ctx, group, password)
	if err == nil {
		return files, nil
	}
	p.logger.Warn().Err(err).Str("group", group.BaseName).Msg("Failed to process file group")
	if p.sampleNamed(group) || (group.Type == storage.NZBFileTypeZip && len(group.Files) > 1) {
		return nil, &proofWithheldError{err: err}
	}
	return nil, err
}

func (p *NZBParser) processFileGroup(
	ctx context.Context,
	group *FileGroup,
	password string,
) ([]*storage.NZBFile, error) {
	if err := p.enrichGroupWithFileInfo(ctx, group); err != nil {
		return nil, err
	}
	switch group.Type {
	case storage.NZBFileTypeMedia:
		file, err := p.processMediaFile(group, password)
		if err != nil {
			return nil, err
		}
		return []*storage.NZBFile{file}, nil
	case storage.NZBFileTypeRar, storage.NZBFileTypeSevenZip, storage.NZBFileTypeZip:
		return p.processArchive(ctx, group, password)
	case storage.NZBFileTypeIgnore, storage.NZBFileTypeUnknown:
	}
	return nil, fmt.Errorf("unsupported file type: %v", group.Type)
}

func (p *NZBParser) enrichGroupWithFileInfo(ctx context.Context, group *FileGroup) error {
	sortGroupFiles(group)
	reference := slices.MaxFunc(group.Files, func(a, b manifest.File) int {
		return len(a.Segments) - len(b.Segments)
	})
	if len(reference.Segments) == 0 {
		return fmt.Errorf("no segments in the reference file of group %s", group.BaseName)
	}
	last := group.Files[len(group.Files)-1]
	fetch := filesToSize(group.Files, reference, last)
	headers, err := p.fetchHeaders(ctx, fetch)
	if err != nil {
		return err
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
	return nil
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

func (p *NZBParser) fetchHeaders(ctx context.Context, files []manifest.File) ([]*nntp.YencMetadata, error) {
	headers := make([]*nntp.YencMetadata, len(files))
	fetches := boundedPool(ctx, p.maxConcurrent)
	for i, file := range files {
		fetches.Go(func(ctx context.Context) error {
			data, err := fetchFileHeader(ctx, p.source, file)
			if err != nil {
				return fmt.Errorf("fetch header of %q: %w", file.Filename, err)
			}
			headers[i] = data
			return nil
		})
	}
	return headers, fetches.Wait()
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
func (p *NZBParser) processMediaFile(group *FileGroup, password string) (*storage.NZBFile, error) {
	if len(group.Files) == 0 {
		return nil, fmt.Errorf("media group has no files")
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
		return nil, fmt.Errorf("media group has no extension (file %q, yEnc name %q)",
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
		totalSize, segments, err := getNZBSegments(index, nzbFile, group)
		if err != nil && slices.ContainsFunc(group.Files, ambiguousNumbering) {
			return nil, untypedHoles(err)
		}
		if err != nil {
			return nil, err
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
	return file, nil
}

func statDetail(group *FileGroup, segment manifest.Segment, err error) error {
	filename := group.ActualFilename
	if filename == "" {
		filename = group.BaseName
	}
	return fmt.Errorf("failed to stat segment %s <%s>: %w", filename, segment.MessageID, err)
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
