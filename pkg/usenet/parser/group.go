package parser

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sourcegraph/conc/iter"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

var (
	rarMainPattern       = regexp.MustCompile(`\.rar$`)
	rarPartPattern       = regexp.MustCompile(`(?:\.r\d{2,3}|\.[s-y]\d{2})$`)
	rarVolumePattern     = regexp.MustCompile(`\.part(\d+)\.rar$`)
	numberedPattern      = regexp.MustCompile(`\.(?:rar|7z|zip)\.(\d{3})$`)
	sevenZMainPattern    = regexp.MustCompile(`\.7z$`)
	sevenZPartPattern    = regexp.MustCompile(`\.7z\.\d{3}$`)
	zipPartPattern       = regexp.MustCompile(`\.z\d{2,3}$`)
	extWithNumberPattern = regexp.MustCompile(`\.[^ "\.]*\.\d+$`)
	partPattern          = regexp.MustCompile(`(?i)\.part\d+\.[^ "\.]*$`)
	regularExtPattern    = regexp.MustCompile(`\.[^ "\.]*$`)
)

type fileAnalysisResult struct {
	fileSize     int64 // Total decoded size of the NZB file entry.
	lastFileSize int64 // Total decoded size of the last NZB file entry in the group.
	segmentSize  int64 // Decoded size of a single yEnc part/segment.
	lastFileKey  string
}

type contentResult struct {
	file            manifest.File
	fileType        storage.NZBFileType
	actualFilename  string
	articleObserved bool
	fileSize        int64 // decoded size of the part (from yEnc), if available
	segmentSize     int64 // decoded size of a segment (from yEnc), if available
	partNumber      int64 // yEnc part number, if available
	partBegin       int64 // yEnc begin offset, if available
	notFound        bool  // every probed article was missing
	proof           proof
	unread          error
}

type filePartMeta struct {
	fileSize    int64
	segmentSize int64
	partNumber  int64
	partBegin   int64
}

type FileGroup struct {
	BaseName        string
	key             string
	ActualFilename  string
	Type            storage.NZBFileType
	Files           []manifest.File
	metadata        *fileAnalysisResult
	fileMeta        map[string]filePartMeta
	Groups          map[string]struct{}
	articleObserved bool
	refused         refusal
	doubt           string
}

type detection struct {
	allMissing bool
	withheld   string
	proofs     []proof
	unread     error
}

func (d *detection) add(result contentResult, doubt string) {
	d.allMissing = result.notFound && (d.allMissing || len(d.proofs) == 0)
	d.proofs = append(d.proofs, result.proof)
	d.withheld = cmp.Or(d.withheld, doubt)
}

func (f *FileGroup) getMetadata() *fileAnalysisResult {
	if f.metadata != nil {
		return f.metadata
	}
	// Heuristic: assume segment is ~97% of reported bytes (yEnc overhead)
	if len(f.Files) == 0 || len(f.Files[0].Segments) == 0 {
		return &fileAnalysisResult{}
	}

	metadata := &fileAnalysisResult{}
	// Estimate actual segment size from reported bytes (account for ~3% yEnc overhead)
	reportedBytes := f.Files[0].Segments[0].Bytes
	if reportedBytes <= 0 {
		reportedBytes = 750000 // Default 750KB segment
	}
	metadata.segmentSize = estimateDecodedSize(reportedBytes)
	if metadata.segmentSize <= 0 {
		metadata.segmentSize = reportedBytes
	}
	metadata.fileSize = metadata.segmentSize * int64(len(f.Files[0].Segments))
	metadata.lastFileSize = metadata.segmentSize * int64(len(f.Files[len(f.Files)-1].Segments))
	f.metadata = metadata
	return f.metadata
}

func (p *NZBParser) groupFiles(
	ctx context.Context,
	files []manifest.File,
	nzbName string,
) (map[string]*FileGroup, detection) {
	numberByDocumentOrder(files)

	var unknownFiles []manifest.File
	var allFiles []contentResult

	for _, file := range files {
		if len(file.Segments) == 0 {
			continue
		}

		fileType := p.detectFileType(file.Filename)
		if fileType == storage.NZBFileTypeIgnore {
			continue
		}

		if fileType == storage.NZBFileTypeUnknown {
			unknownFiles = append(unknownFiles, file)
		} else {
			allFiles = append(allFiles, contentResult{
				file:           file,
				fileType:       fileType,
				actualFilename: file.Filename,
			})
		}
	}

	unknownResults := p.batchDetectContentTypes(ctx, unknownFiles)

	// Only detected, supported content proceeds to logical grouping.
	for _, result := range unknownResults {
		if result.fileType != storage.NZBFileTypeUnknown && result.fileType != storage.NZBFileTypeIgnore {
			allFiles = append(allFiles, result)
		}
	}

	groups := p.groupProcessedFiles(allFiles)
	p.claimArchiveVolumes(ctx, groups, unknownResults)

	// Merge obfuscated RAR groups - when subjects are random strings,
	// each RAR volume gets its own group. This merges them back together.
	groups = p.mergeObfuscatedRarGroups(groups)

	found, refused := p.splitDetections(unknownResults, nzbName)
	if len(groups) == 0 && len(found.proofs) == 0 {
		found = refused
	}
	for _, result := range unknownResults {
		found.unread = cmp.Or(found.unread, result.unread)
	}
	return groups, found
}

func (p *NZBParser) splitDetections(results []contentResult, nzbName string) (detection, detection) {
	var allowed, refused detection
	for _, result := range results {
		switch {
		case result.fileType != storage.NZBFileTypeUnknown:
			allowed.add(result, "")
		case p.refusedUnknown(result, nzbName):
			refused.add(result, p.unknownFileDoubt(result, nzbName))
		default:
			allowed.add(result, p.unknownFileDoubt(result, nzbName))
		}
	}
	return allowed, refused
}

func (p *NZBParser) refusedUnknown(result contentResult, nzbName string) bool {
	if p.sampleAmong(result.file.Filename, result.actualFilename) {
		return true
	}
	return result.proof.verdict == VerdictArticlesMissing &&
		p.nameRefusal(unknownFileName{result.file.Filename, nzbName}) != refusalNone
}

func (p *NZBParser) unknownFileDoubt(result contentResult, nzbName string) string {
	if result.proof.verdict != VerdictArticlesMissing {
		return fmt.Sprintf("unidentified file %q: %s", result.file.Filename, result.proof.rule)
	}
	return p.nameDoubt(unknownFileName{result.file.Filename, nzbName}, result.file.Filename)
}

// numberByDocumentOrder assigns XML document order as Number when every file
// shares one Number. This preserves upload order for obfuscated archives whose
// subject lines carry no [X/Y] file number.
func numberByDocumentOrder(files []manifest.File) {
	if len(files) <= 1 {
		return
	}
	for _, f := range files[1:] {
		if f.Number != files[0].Number {
			return
		}
	}
	for i := range files {
		files[i].Number = i + 1
	}
}

// Batch process unknown files in parallel.
func (p *NZBParser) batchDetectContentTypes(ctx context.Context, unknownFiles []manifest.File) []contentResult {
	if len(unknownFiles) == 0 {
		return nil
	}

	// Use up to maxConcurrent workers — same budget as the rest of the parser.
	workers := min(len(unknownFiles), p.maxConcurrent)

	mapper := iter.Mapper[manifest.File, contentResult]{
		MaxGoroutines: workers, // limit concurrency
	}

	mapped := mapper.Map(unknownFiles, func(f *manifest.File) contentResult {
		result, err := p.inspectFileByContent(ctx, *f)
		if err != nil {
			p.logger.Trace().
				Err(err).
				Str("file", f.Filename).
				Msg("Failed to detect file type by content")
			if nntp.IsTransientError(err) {
				result.unread = err
			}
		}

		return result
	})

	return mapped
}

// Group already processed files (fast).
func (p *NZBParser) groupProcessedFiles(allFiles []contentResult) map[string]*FileGroup {
	groups := make(map[string]*FileGroup)

	for _, item := range allFiles {
		// Skip unwanted files
		if item.fileType == storage.NZBFileTypeIgnore {
			continue
		}

		// If we only got the name from yEnc, try to infer type from it.
		if item.fileType == storage.NZBFileTypeUnknown && item.actualFilename != "" {
			if detected := p.detectFileType(item.actualFilename); detected != storage.NZBFileTypeUnknown {
				item.fileType = detected
			}
		}

		key, base := p.groupKeyFor(item)
		group := groupFor(groups, key, base, item)

		group.add(item)
	}

	return groups
}

// groupKeyFor groups by the yEnc name when it differs from the subject name.
func (p *NZBParser) groupKeyFor(item contentResult) (string, string) {
	base, name := item.file.BaseFilename, item.file.Filename
	if item.actualFilename != "" && item.actualFilename != item.file.Filename {
		base, name = p.getBaseFilename(item.actualFilename), item.actualFilename
	}
	if item.fileType == storage.NZBFileTypeMedia {
		return base + "\x00" + strings.ToLower(filepath.Ext(name)), base
	}
	return base, base
}

// groupFor returns the group for key, creating it or upgrading its type and
// filename from item.
func groupFor(groups map[string]*FileGroup, key, base string, item contentResult) *FileGroup {
	group, exists := groups[key]
	if !exists {
		group = &FileGroup{
			ActualFilename: item.actualFilename,
			BaseName:       base,
			key:            key,
			Type:           item.fileType,
			Files:          []manifest.File{},
			fileMeta:       make(map[string]filePartMeta),
			Groups:         make(map[string]struct{}),
		}
		groups[key] = group
	} else if group.Type == storage.NZBFileTypeUnknown && item.fileType != storage.NZBFileTypeUnknown {
		group.Type = item.fileType
	}
	if group.ActualFilename == "" && item.actualFilename != "" {
		group.ActualFilename = item.actualFilename
	}
	group.articleObserved = group.articleObserved || item.articleObserved
	return group
}

func (item contentResult) partMeta() filePartMeta {
	return filePartMeta{
		fileSize:    item.fileSize,
		segmentSize: item.segmentSize,
		partNumber:  item.partNumber,
		partBegin:   item.partBegin,
	}
}

func (m filePartMeta) hasData() bool {
	return m.fileSize > 0 || m.segmentSize > 0 || m.partNumber > 0 || m.partBegin > 0
}

// fillInto returns current with its unset fields taken from m.
func (m filePartMeta) fillInto(current filePartMeta) filePartMeta {
	if current.fileSize == 0 {
		current.fileSize = max(m.fileSize, 0)
	}
	if current.segmentSize == 0 {
		current.segmentSize = max(m.segmentSize, 0)
	}
	if current.partNumber == 0 {
		current.partNumber = max(m.partNumber, 0)
	}
	if current.partBegin == 0 {
		current.partBegin = max(m.partBegin, 0)
	}
	return current
}

// overwrite returns current with every positive field of m replacing it.
func (m filePartMeta) overwrite(current filePartMeta) filePartMeta {
	if m.fileSize > 0 {
		current.fileSize = m.fileSize
	}
	if m.segmentSize > 0 {
		current.segmentSize = m.segmentSize
	}
	if m.partNumber > 0 {
		current.partNumber = m.partNumber
	}
	if m.partBegin > 0 {
		current.partBegin = m.partBegin
	}
	return current
}

// mergeFileMeta updates the metadata stored under key (ignored when empty).
func (f *FileGroup) mergeFileMeta(key string, update func(filePartMeta) filePartMeta) {
	if key == "" {
		return
	}
	if f.fileMeta == nil {
		f.fileMeta = make(map[string]filePartMeta)
	}
	f.fileMeta[key] = update(f.fileMeta[key])
}

func (p *NZBParser) getBaseFilename(filename string) string {
	if filename == "" {
		return ""
	}

	// First remove any quotes and trim spaces
	cleaned := strings.Trim(filename, `" -`)

	// Check for part\d+\.[^ "\.]* (part files like .part01.rar)

	if partPattern.MatchString(cleaned) {
		return partPattern.ReplaceAllString(cleaned, "")
	}

	// Check for [^ "\.]*\.\d+ (extensions with numbers like .7z.001, .r01, etc.)
	if extWithNumberPattern.MatchString(cleaned) {
		return extWithNumberPattern.ReplaceAllString(cleaned, "")
	}

	// Check for regular extensions [^ "\.]*

	if regularExtPattern.MatchString(cleaned) {
		return regularExtPattern.ReplaceAllString(cleaned, "")
	}

	return cleaned
}

// Simplified file type detection.
func (p *NZBParser) detectFileType(filename string) storage.NZBFileType {
	lower := strings.ToLower(filename)

	// Check for media first
	if utils.IsMediaFile(lower) {
		return storage.NZBFileTypeMedia
	}

	if rarMainPattern.MatchString(lower) || rarPartPattern.MatchString(lower) {
		return storage.NZBFileTypeRar
	}

	// Check for 7z files
	if sevenZMainPattern.MatchString(lower) || sevenZPartPattern.MatchString(lower) {
		return storage.NZBFileTypeSevenZip
	}

	if strings.HasSuffix(lower, ".zip") || zipPartPattern.MatchString(lower) || strings.HasSuffix(lower, ".tar") ||
		strings.HasSuffix(lower, ".gz") || strings.HasSuffix(lower, ".bz2") {
		if strings.HasSuffix(lower, ".zip") || zipPartPattern.MatchString(lower) {
			return storage.NZBFileTypeZip
		}
		return storage.NZBFileTypeUnknown
	}

	// Check for ignored file types
	switch filepath.Ext(lower) {
	case ".sfv", ".nfo", ".jpg", ".png", ".txt", ".srt", ".idx", ".sub", ".par2":
		return storage.NZBFileTypeIgnore
	}
	if ext := filepath.Ext(lower); len(ext) > 1 && strings.Trim(ext[1:], "0123456789") != "" &&
		p.fileFilter != nil && p.fileFilter(filename, 0) == nil {
		return storage.NZBFileTypeMedia
	}
	return storage.NZBFileTypeUnknown
}

func sortFileGroups(groups []*FileGroup) {
	slices.SortFunc(groups, func(a, b *FileGroup) int {
		return cmp.Or(
			cmp.Compare(fileGroupOrder(a), fileGroupOrder(b)),
			cmp.Compare(a.BaseName, b.BaseName),
			cmp.Compare(a.key, b.key),
		)
	})
}

func fileGroupOrder(group *FileGroup) int {
	if group == nil || len(group.Files) == 0 {
		return math.MaxInt
	}
	order := group.Files[0].Order
	for _, file := range group.Files[1:] {
		order = min(order, file.Order)
	}
	return order
}

func (p *NZBParser) inspectFileByContent(ctx context.Context, file manifest.File) (contentResult, error) {
	result := contentResult{file: file, fileType: storage.NZBFileTypeUnknown}
	if len(file.Segments) == 0 {
		result.proof = withheld("file without segments", file.Filename)
		return result, fmt.Errorf("no segments in file %s", file.Filename)
	}

	// Prefer the first/header-shaped articles, but keep searching when an
	// early part is definitively missing. Only one healthy article body is
	// needed for yEnc filename and magic-byte detection.
	walk, err := fetchFileHeaderPrefix(ctx, p.source, file, defaultMaxSnippetSize)
	result.proof, result.notFound = walk.proof, walk.notFound
	if err != nil {
		return result, fmt.Errorf("failed to fetch segment header for file %s: %w", file.Filename, err)
	}
	data := walk.meta
	result.actualFilename = data.Name
	result.articleObserved = true
	result.fileSize = data.Size
	result.segmentSize = decodedPartSize(data)
	result.partNumber = data.Part
	result.partBegin = data.Begin

	if data.Name != "" {
		fileType := p.detectFileType(data.Name)
		if fileType != storage.NZBFileTypeUnknown {
			result.fileType = fileType
			return result, nil
		}
	}

	fileType, inferredExtension := p.detectFileTypeAndExtensionFromContent(data.Snippet)
	result.fileType = fileType
	if result.fileType == storage.NZBFileTypeMedia && inferredExtension != "" &&
		p.detectFileType(result.actualFilename) == storage.NZBFileTypeUnknown {
		if result.actualFilename == "" {
			result.actualFilename = file.Filename
		}
		result.actualFilename += inferredExtension
	}
	return result, nil
}

func decodedPartSize(data *nntp.YencMetadata) int64 {
	if data == nil {
		return 0
	}
	if data.PartSize > 0 {
		return data.PartSize
	}
	// Begin/End are one-based yEnc positions. An all-zero pair means the
	// metadata did not provide a range; treating it as one byte poisons every
	// subsequent segment offset.
	if data.Begin > 0 && data.End >= data.Begin {
		return data.End - data.Begin + 1
	}
	return 0
}

// contentSignature maps leading bytes to a file type and, when specific
// enough to build a streamable filename, a canonical extension.
type contentSignature struct {
	fileType  storage.NZBFileType
	extension string
	parts     []signaturePart
}

// signaturePart requires magic at offset.
type signaturePart struct {
	offset int
	magic  string
}

func (sig contentSignature) matches(data []byte) bool {
	for _, part := range sig.parts {
		end := part.offset + len(part.magic)
		if len(data) < end || string(data[part.offset:end]) != part.magic {
			return false
		}
	}
	return true
}

// contentSignatures lists signatures in match order. Parity data comes first:
// it is not playable content, including when the filename is obfuscated.
func contentSignatures() []contentSignature {
	return []contentSignature{
		{storage.NZBFileTypeIgnore, "", []signaturePart{{0, "PAR2\x00PKT"}}},
		{storage.NZBFileTypeRar, "", []signaturePart{{0, "Rar!\x1a\x07\x00"}}},
		{storage.NZBFileTypeRar, "", []signaturePart{{0, "Rar!\x1a\x07\x01\x00"}}},
		{storage.NZBFileTypeMedia, ".epub", []signaturePart{{0, "PK\x03\x04"}, {30, "mimetypeapplication/epub+zip"}}},
		{storage.NZBFileTypeZip, "", []signaturePart{{0, "PK\x03\x04"}}},
		{storage.NZBFileTypeZip, "", []signaturePart{{0, "PK\x07\x08"}}},
		{storage.NZBFileTypeMedia, ".mobi", []signaturePart{{60, "BOOKMOBI"}}},
		{storage.NZBFileTypeMedia, ".pdf", []signaturePart{{0, "%PDF-"}}},
		{storage.NZBFileTypeMedia, ".m4b", []signaturePart{{4, "ftypM4B "}}},
		{storage.NZBFileTypeMedia, ".m4a", []signaturePart{{4, "ftypM4A "}}},
		{storage.NZBFileTypeSevenZip, "", []signaturePart{{0, "7z\xBC\xAF\x27\x1C"}}},
		{storage.NZBFileTypeMedia, ".mkv", []signaturePart{{0, "\x1A\x45\xDF\xA3"}}},
		{storage.NZBFileTypeMedia, ".mp4", []signaturePart{{4, "ftyp"}}},
		{storage.NZBFileTypeMedia, ".avi", []signaturePart{{0, "RIFF"}, {8, "AVI "}}},
		{storage.NZBFileTypeMedia, ".mpg", []signaturePart{{0, "\x00\x00\x01\xBA"}}}, // MPEG program stream
		{storage.NZBFileTypeMedia, ".mpg", []signaturePart{{0, "\x00\x00\x01\xB3"}}}, // MPEG video stream
		// Transport stream: the next 188-byte packet's sync byte must follow.
		{storage.NZBFileTypeMedia, ".ts", []signaturePart{{0, "\x47"}, {tsPacketSize, "\x47"}}},
	}
}

// tsPacketSize is the MPEG transport stream packet length.
const tsPacketSize = 188

// detectFileTypeAndExtensionFromContent classifies an extensionless post from
// its leading bytes and returns a canonical extension when the signature is
// specific enough to build a streamable filename.
func (p *NZBParser) detectFileTypeAndExtensionFromContent(data []byte) (storage.NZBFileType, string) {
	for _, sig := range contentSignatures() {
		if sig.matches(data) {
			return sig.fileType, sig.extension
		}
	}
	return storage.NZBFileTypeUnknown, ""
}

// fileMetaKey returns a stable key for associating per-file metadata.
func fileMetaKey(file manifest.File) string {
	if len(file.Segments) > 0 {
		return "m:" + file.Segments[0].MessageID
	}
	if file.Subject != "" {
		return "s:" + file.Subject
	}
	if file.Number > 0 {
		return fmt.Sprintf("n:%d", file.Number)
	}
	return ""
}

func (f *FileGroup) add(item contentResult) {
	f.articleObserved = f.articleObserved || item.articleObserved
	if item.actualFilename != "" {
		item.file.Filename = item.actualFilename
	}
	f.Files = append(f.Files, item.file)
	for _, name := range item.file.Groups {
		f.Groups[name] = struct{}{}
	}
	if incoming := item.partMeta(); incoming.hasData() {
		f.mergeFileMeta(fileMetaKey(item.file), incoming.fillInto)
	}
}

func sortGroupFiles(group *FileGroup) {
	slices.SortFunc(group.Files, func(a, b manifest.File) int {
		return cmp.Or(
			cmp.Compare(volumeOrder(a.Filename), volumeOrder(b.Filename)),
			cmp.Compare(a.Number, b.Number),
			cmp.Compare(a.Filename, b.Filename),
		)
	})
}

const (
	unnamedVolume  = math.MaxInt
	lastZIPVolume  = math.MaxInt - 1
	volumesPerRune = 100
)

func volumeOrder(name string) int {
	lower := strings.ToLower(name)
	for _, pattern := range []*regexp.Regexp{rarVolumePattern, numberedPattern} {
		if match := pattern.FindStringSubmatch(lower); match != nil {
			return parseVolume(match[1], 0)
		}
	}
	ext := filepath.Ext(lower)
	switch {
	case ext == ".rar" || ext == ".7z":
		return 0
	case ext == ".zip":
		return lastZIPVolume
	case zipPartPattern.MatchString(ext):
		return parseVolume(ext[2:], 0)
	case rarPartPattern.MatchString(ext):
		return parseVolume(ext[2:], 1+int(ext[1]-'r')*volumesPerRune)
	}
	return unnamedVolume
}

func parseVolume(digits string, base int) int {
	number, err := strconv.Atoi(digits)
	if err != nil {
		return unnamedVolume
	}
	return base + number
}
