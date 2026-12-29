package parser

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive/rar"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive/sevenzip"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive/zip"
)

const maxArchiveDepth = 4

type archiveSet struct {
	kind   storage.NZBFileType
	base   string
	vols   []archive.Volume
	layout *segmentLayout
	depth  int
	audit  *readAudit
}

type archiveVolume struct {
	name     string
	size     int64
	segments []storage.NZBSegment
}

type archiveContents struct {
	files      []*storage.NZBFile
	nested     []*nestedArchive
	compressed int
	locked     int
	lost       lostEntries
}

type archiveListing struct {
	files []*storage.NZBFile
	lost  lostEntries
	proof proof
}

type nestedArchive struct {
	kind    storage.NZBFileType
	base    string
	volumes []archiveVolume
}

func newArchiveSet(kind storage.NZBFileType, base string, volumes []archiveVolume) (*archiveSet, error) {
	set := &archiveSet{kind: kind, base: base, audit: &readAudit{}}
	var segments []storage.NZBSegment
	for _, volume := range volumes {
		segments = append(segments, volume.segments...)
		set.vols = append(set.vols, archive.Volume{Name: volume.name, Size: volume.size})
	}
	layout, err := newSegmentLayout(segments)
	if err != nil {
		return nil, fmt.Errorf("lay out %s archive: %w", kind, err)
	}
	set.layout = layout
	return set, nil
}

func (p *NZBParser) processArchive(
	ctx context.Context,
	group *FileGroup,
	passwords []string,
) ([]*storage.NZBFile, proof, error) {
	unusable := withheld("unusable archive volumes", group.BaseName)
	if len(group.Files) == 0 {
		return nil, unusable, fmt.Errorf("archive group %s has no posted files", group.BaseName)
	}
	volumes := make([]archiveVolume, 0, len(group.Files))
	for i, file := range group.Files {
		size, segments, _, err := getNZBSegments(i, file, group)
		if err != nil {
			return nil, unusable, fmt.Errorf("archive volume: %w", err)
		}
		volumes = append(volumes, archiveVolume{name: file.Filename, size: size, segments: segments})
	}
	set, err := newArchiveSet(group.Type, group.BaseName, volumes)
	if err != nil {
		return nil, unusable, err
	}
	set.audit.expect(volumes)
	listing, err := p.listArchive(ctx, set, passwords)
	verdict := p.archiveProof(ctx, group, set, listing, err)
	if err != nil {
		return nil, verdict, err
	}
	groups := slices.Sorted(maps.Keys(group.Groups))
	for _, file := range listing.files {
		file.Groups = groups
	}
	return listing.files, verdict, nil
}

func (p *NZBParser) openWith(reader io.ReaderAt, set *archiveSet, password string, several bool) openedArchive {
	entries, err := listEntries(reader, set, password)
	if err != nil {
		opened := openedArchive{
			key: keySettled, proof: set.faultProof(err), err: fmt.Errorf("list %s archive: %w", set.kind, err),
		}
		if archive.FaultOf(err) == archive.FaultPassword {
			opened.key = keyRejected
		}
		return opened
	}
	unmapped := withheld("an entry cannot be mapped to articles", set.base)
	trust, err := p.trustOf(reader, entries, several)
	if err != nil {
		return openedArchive{key: keySettled, proof: unmapped, err: fmt.Errorf("check the archive password: %w", err)}
	}
	contents, err := p.sortEntries(set, entries, password)
	if err != nil {
		return openedArchive{key: keySettled, proof: unmapped, err: err}
	}
	return openedArchive{contents: contents, key: trust}
}

func (p *NZBParser) listArchive(ctx context.Context, set *archiveSet, passwords []string) (archiveListing, error) {
	reader := &articleReaderAt{
		ctx: ctx, source: p.source, layout: set.layout, workers: p.maxConcurrent, audit: set.audit,
	}
	opened := p.openArchive(reader, set, passwords)
	if opened.err != nil {
		return archiveListing{proof: opened.proof}, opened.err
	}
	contents := opened.contents
	listing := archiveListing{files: contents.files, lost: contents.lost}
	for _, nested := range contents.nested {
		inner, nestedErr := p.listNested(ctx, nested, passwords, set)
		if nestedErr != nil {
			if len(contents.files) > 0 || len(contents.nested) > 1 {
				inner.proof = inner.proof.unless("the archive holds more than the nested one that failed")
			}
			return inner, fmt.Errorf("nested archive %q: %w", nested.base, nestedErr)
		}
		listing.files = append(listing.files, inner.files...)
		listing.lost = listing.lost.plus(inner.lost)
	}
	listing.proof = listing.lost.proof(set.base)
	if len(listing.files) == 0 {
		return listing, contents.nothingStreamable(set.kind)
	}
	return listing, nil
}

func listEntries(reader io.ReaderAt, set *archiveSet, password string) ([]archive.Entry, error) {
	switch set.kind {
	case storage.NZBFileTypeRar:
		return rar.List(reader, set.vols, password)
	case storage.NZBFileTypeSevenZip:
		return sevenzip.List(reader, set.vols, password)
	case storage.NZBFileTypeZip:
		return zip.List(reader, set.vols, password)
	case storage.NZBFileTypeMedia, storage.NZBFileTypeIgnore, storage.NZBFileTypeUnknown:
	}
	return nil, fmt.Errorf("unsupported archive type %q", set.kind)
}

func (p *NZBParser) sortEntries(set *archiveSet, entries []archive.Entry, password string) (*archiveContents, error) {
	contents := &archiveContents{}
	for _, entry := range entries {
		internal := NormalizeArchivePath(entry.Path)
		wanted := p.wantsEntry(path.Base(internal), entry.Size)
		switch {
		case internal == "" || entry.Size <= 0:
			continue
		case !entry.Stored:
			contents.compressed++
			contents.lost.compressed = contents.lost.compressed || wanted
			continue
		case !entry.Streamable():
			contents.locked++
			contents.lost.locked = contents.lost.locked || wanted && (password == "" || entry.Refused)
			contents.lost.undecryptable = contents.lost.undecryptable || wanted && password != "" && !entry.Refused
			continue
		}
		volume, err := set.locate(internal, entry)
		if err != nil {
			return nil, err
		}
		if kind := p.detectFileType(volume.name); !entry.Encrypted && isArchive(kind) {
			contents.addNested(kind, p.getBaseFilename(volume.name), volume)
			continue
		}
		contents.files = append(contents.files, archivedFile(set.kind, internal, entry, volume, password))
	}
	return contents, nil
}

func isArchive(kind storage.NZBFileType) bool {
	return kind == storage.NZBFileTypeRar || kind == storage.NZBFileTypeSevenZip || kind == storage.NZBFileTypeZip
}

func (s *archiveSet) locate(internal string, entry archive.Entry) (archiveVolume, error) {
	name := path.Base(internal)
	located := archiveVolume{name: cmp.Or(utils.RemoveInvalidChars(name), name)}
	for _, run := range entry.Ranges {
		segments, err := s.layout.slice(run.Offset, run.Length, located.size)
		if err != nil {
			return archiveVolume{}, fmt.Errorf("map %q to articles: %w", internal, err)
		}
		located.segments = append(located.segments, segments...)
		located.size += run.Length
	}
	if len(located.segments) == 0 {
		return archiveVolume{}, fmt.Errorf("map %q to articles: the archive holds none of its data", internal)
	}
	return located, nil
}

func archivedFile(
	kind storage.NZBFileType,
	internal string,
	entry archive.Entry,
	located archiveVolume,
	password string,
) *storage.NZBFile {
	file := &storage.NZBFile{
		Name:         located.name,
		InternalPath: internal,
		Segments:     located.segments,
		Password:     password,
		FileType:     kind,
		Size:         entry.Size,
		IsStored:     true,
		IsEncrypted:  entry.Encrypted,
	}
	if !entry.Encrypted {
		file.Size = min(entry.Size, located.size)
	}
	if entry.AES != nil {
		file.EncryptionKey, file.EncryptionIV = entry.AES.Key, entry.AES.IV
	}
	return file
}

func (c *archiveContents) addNested(kind storage.NZBFileType, base string, volume archiveVolume) {
	at := slices.IndexFunc(c.nested, func(n *nestedArchive) bool { return n.kind == kind && n.base == base })
	if at < 0 {
		at = len(c.nested)
		c.nested = append(c.nested, &nestedArchive{kind: kind, base: base})
	}
	c.nested[at].volumes = append(c.nested[at].volumes, volume)
}

func (c *archiveContents) nothingStreamable(kind storage.NZBFileType) error {
	var reasons []string
	if c.compressed > 0 {
		reasons = append(reasons, fmt.Sprintf("%d compressed", c.compressed))
	}
	if c.locked > 0 {
		reasons = append(reasons, fmt.Sprintf("%d encrypted without a usable key", c.locked))
	}
	if len(reasons) == 0 {
		return fmt.Errorf("%s archive has no files", kind)
	}
	return fmt.Errorf("%s archive has no streamable files: %s", kind, strings.Join(reasons, ", "))
}

func (p *NZBParser) listNested(
	ctx context.Context,
	nested *nestedArchive,
	passwords []string,
	outer *archiveSet,
) (archiveListing, error) {
	if outer.depth >= maxArchiveDepth {
		return archiveListing{proof: withheld("archives are nested too deep", nested.base)},
			errors.New("archives are nested too deep")
	}
	slices.SortStableFunc(nested.volumes, func(a, b archiveVolume) int {
		return cmp.Compare(volumeOrder(a.name), volumeOrder(b.name))
	})
	set, err := newArchiveSet(nested.kind, nested.base, nested.volumes)
	if err != nil {
		return archiveListing{proof: withheld("unusable archive volumes", nested.base)}, err
	}
	set.depth, set.audit = outer.depth+1, outer.audit
	return p.listArchive(ctx, set, passwords)
}

func NormalizeArchivePath(name string) string {
	trimmed := strings.TrimSpace(name)
	trimmed = strings.TrimLeft(trimmed, "./")
	if trimmed == "" {
		return ""
	}
	trimmed = strings.ReplaceAll(trimmed, "\\", "/")
	trimmed = path.Clean(trimmed)
	return strings.Trim(trimmed, "/")
}
