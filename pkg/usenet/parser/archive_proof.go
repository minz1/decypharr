package parser

import (
	"context"
	"slices"

	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

const ruleSizeUnread = "a volume size cannot be confirmed"

type lostEntries struct {
	compressed    bool
	locked        bool
	undecryptable bool
}

func (l lostEntries) plus(other lostEntries) lostEntries {
	return lostEntries{
		compressed:    l.compressed || other.compressed,
		locked:        l.locked || other.locked,
		undecryptable: l.undecryptable || other.undecryptable,
	}
}

func (l lostEntries) proof(unit string) proof {
	switch {
	case l.locked:
		return proven(VerdictArchiveEncrypted, "the files need a password", unit)
	case l.compressed:
		return proven(VerdictArchiveUnsupported, "the files are compressed", unit)
	case l.undecryptable:
		return proven(VerdictArchiveUnsupported, "the files use an encryption that cannot be streamed", unit)
	}
	return withheld("the archive holds no allowed file", unit)
}

func (p *NZBParser) wantsEntry(name string, size int64) bool {
	if isArchive(p.detectFileType(name)) {
		return true
	}
	refused, _ := p.refusalOf(name, size)
	return refused == refusalNone
}

func (s *archiveSet) faultProof(err error) proof {
	switch archive.FaultOf(err) {
	case archive.FaultPassword:
		return proven(VerdictArchiveEncrypted, "no known password opens the archive", s.base)
	case archive.FaultBroken:
		if !s.inProvenOrder() {
			return withheld("the order of the volumes is not proven", s.base)
		}
		return proven(VerdictArchiveBroken, "the archive header is damaged", s.base)
	case archive.FaultFormat:
		return withheld("the archive structure is not recognised", s.base)
	case archive.FaultNone:
	}
	return withheld("the archive cannot be read", s.base)
}

func (s *archiveSet) inProvenOrder() bool {
	if len(s.vols) == 1 {
		return true
	}
	first := volumeOrder(s.vols[0].Name)
	if first > 1 {
		return false
	}
	for i, volume := range s.vols {
		if volumeOrder(volume.Name) != first+i {
			return false
		}
	}
	return true
}

func (p *NZBParser) archiveProof(
	ctx context.Context,
	group *FileGroup,
	set *archiveSet,
	listing archiveListing,
	err error,
) proof {
	if err == nil && (listing.lost == lostEntries{} || slices.ContainsFunc(listing.files, p.allowsOutput)) {
		return proof{}
	}
	switch {
	case listing.proof.verdict == VerdictNone:
		return listing.proof
	case set.audit.failed.Load():
		return listing.proof.unless("a read of the archive failed")
	}
	return listing.proof.unless(p.sizeDoubt(ctx, group, set))
}

func (p *NZBParser) allowsOutput(file *storage.NZBFile) bool {
	refused, _ := p.refusalOf(file.Name, file.Size)
	return refused == refusalNone
}

func (p *NZBParser) sizeDoubt(ctx context.Context, group *FileGroup, set *archiveSet) string {
	posted := make([]int64, len(group.Files))
	var unknown []manifest.File
	for i, file := range group.Files {
		if posted[i] = group.fileMeta[fileMetaKey(file)].fileSize; posted[i] <= 0 {
			unknown = append(unknown, file)
		}
	}
	headers, _, err := p.fetchHeaders(ctx, unknown)
	if err != nil {
		return ruleSizeUnread
	}
	for i, volume := range set.vols {
		if posted[i] <= 0 {
			posted[i], headers = headers[0].Size, headers[1:]
		}
		if posted[i] != volume.Size {
			return "a volume size differs from the posted one"
		}
	}
	return ""
}
