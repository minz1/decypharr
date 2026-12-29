package parser

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/sourcegraph/conc/iter"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

const (
	sevenZipStartSize  = 32
	sevenZipCRCAt      = 8
	sevenZipOffsetAt   = 12
	sevenZipSizeAt     = 20
	zipSpanMarker      = "PK\x07\x08"
	zipEndMarker       = "PK\x05\x06"
	zipEndSize         = 22
	zipEndDiskAt       = 4
	zipDirectoryDiskAt = 6
	zipDirectoryAt     = 16
	noSpare            = -1
)

type claimedPost struct {
	file  manifest.File
	size  int64
	spare int
}

type volumeWalk struct {
	kind    storage.NZBFileType
	members []claimedPost
	spare   []contentResult
	next    int
	posts   []claimedPost
	covered int64
	total   int64
}

func (p *NZBParser) claimArchiveVolumes(ctx context.Context, groups map[string]*FileGroup, results []contentResult) {
	var spare []contentResult
	for _, result := range results {
		if result.fileType == storage.NZBFileTypeUnknown && result.fileSize > 0 {
			spare = append(spare, result)
		}
	}
	slices.SortStableFunc(spare, func(a, b contentResult) int { return cmp.Compare(a.file.Number, b.file.Number) })

	for _, key := range slices.Sorted(maps.Keys(groups)) {
		if len(spare) == 0 {
			return
		}
		group := groups[key]
		posts, ok := p.findVolumes(ctx, group, spare)
		if !ok {
			continue
		}
		claimed := group.takeVolumes(posts, spare)
		p.logger.Info().
			Str("group", group.BaseName).
			Int("claimed", len(claimed)).
			Msg("Claimed obfuscated archive volumes")
		for i, at := range claimed {
			spare = slices.Delete(spare, at-i, at-i+1)
		}
	}
}

func (p *NZBParser) findVolumes(ctx context.Context, group *FileGroup, spare []contentResult) ([]claimedPost, bool) {
	if group.Type != storage.NZBFileTypeSevenZip && group.Type != storage.NZBFileTypeZip {
		return nil, false
	}
	members := slices.SortedStableFunc(slices.Values(group.Files), func(a, b manifest.File) int {
		return cmp.Compare(a.Number, b.Number)
	})
	first, last := members[0], members[len(members)-1]
	next := sort.Search(len(spare), func(i int) bool { return spare[i].file.Number > first.Number })
	if next == len(spare) || spare[next].file.Number > last.Number+1 {
		return nil, false
	}
	head, err := fetchFileHeaderPrefix(ctx, p.source, first, sevenZipStartSize)
	if err != nil || head.meta.Begin > 1 {
		return nil, false
	}
	total, ok := splitSetSize(group.Type, head.meta.Snippet)
	if !ok {
		return nil, false
	}
	walk := &volumeWalk{
		kind:    group.Type,
		members: p.sizeMembers(ctx, group, members[1:]),
		spare:   spare,
		next:    next,
		posts:   []claimedPost{{file: first, size: head.meta.Size, spare: noSpare}},
		covered: head.meta.Size,
		total:   total,
	}
	if !p.walkVolumes(ctx, walk) || len(walk.members) > 0 {
		return nil, false
	}
	return walk.posts, slices.ContainsFunc(walk.posts, func(post claimedPost) bool { return post.spare != noSpare })
}

func splitSetSize(kind storage.NZBFileType, head []byte) (int64, bool) {
	if kind == storage.NZBFileTypeZip {
		return 0, bytes.HasPrefix(head, []byte(zipSpanMarker))
	}
	if len(head) < sevenZipStartSize ||
		crc32.ChecksumIEEE(
			head[sevenZipOffsetAt:sevenZipStartSize],
		) != binary.LittleEndian.Uint32(
			head[sevenZipCRCAt:],
		) {
		return 0, false
	}
	offset, offsetOK := archive.Int64(binary.LittleEndian.Uint64(head[sevenZipOffsetAt:]))
	size, sizeOK := archive.Int64(binary.LittleEndian.Uint64(head[sevenZipSizeAt:]))
	total := sevenZipStartSize + offset + size
	return total, offsetOK && sizeOK && total > 0
}

func (p *NZBParser) sizeMembers(ctx context.Context, group *FileGroup, files []manifest.File) []claimedPost {
	mapper := iter.Mapper[manifest.File, *nntp.YencMetadata]{MaxGoroutines: p.maxConcurrent}
	headers := mapper.Map(files, func(file *manifest.File) *nntp.YencMetadata {
		if group.fileMeta[fileMetaKey(*file)].fileSize > 0 {
			return nil
		}
		walk, err := fetchFileHeader(ctx, p.source, *file)
		if err != nil {
			return nil
		}
		return walk.meta
	})
	members := make([]claimedPost, len(files))
	for i, file := range files {
		p.recordFileMetadata(group, file, headers[i])
		members[i] = claimedPost{file: file, size: group.fileMeta[fileMetaKey(file)].fileSize, spare: noSpare}
	}
	return members
}

func (p *NZBParser) walkVolumes(ctx context.Context, walk *volumeWalk) bool {
	if walk.kind == storage.NZBFileTypeSevenZip && walk.covered == walk.total {
		return true
	}
	for {
		post, ok := walk.take()
		if !ok {
			return false
		}
		walk.posts = append(walk.posts, post)
		walk.covered += post.size
		full := walk.posts[0].size
		switch {
		case walk.kind == storage.NZBFileTypeSevenZip:
			if walk.covered >= walk.total {
				return walk.covered == walk.total
			}
		case post.size > full:
			return false
		case post.size < full:
			return p.endsZIPSet(ctx, walk.posts)
		}
	}
}

func (w *volumeWalk) take() (claimedPost, bool) {
	spareLeft := w.next < len(w.spare)
	if len(w.members) > 0 && (!spareLeft || w.members[0].file.Number < w.spare[w.next].file.Number) {
		post := w.members[0]
		w.members = w.members[1:]
		order := volumeOrder(post.file.Filename)
		return post, post.size > 0 && (order >= lastZIPVolume || order == len(w.posts)+1)
	}
	if !spareLeft {
		return claimedPost{}, false
	}
	post := claimedPost{file: w.spare[w.next].file, size: w.spare[w.next].fileSize, spare: w.next}
	w.next++
	return post, true
}

func (p *NZBParser) endsZIPSet(ctx context.Context, posts []claimedPost) bool {
	tail := slices.MaxFunc(posts[len(posts)-1].file.Segments, func(a, b manifest.Segment) int {
		return cmp.Compare(a.Number, b.Number)
	})
	body, err := p.source.Body(ctx, tail.MessageID)
	if err != nil {
		return false
	}
	at := bytes.LastIndex(body, []byte(zipEndMarker))
	if at < 0 || len(body)-at < zipEndSize {
		return false
	}
	end := body[at:]
	disk := int(binary.LittleEndian.Uint16(end[zipEndDiskAt:]))
	directoryDisk := int(binary.LittleEndian.Uint16(end[zipDirectoryDiskAt:]))
	directory := int64(binary.LittleEndian.Uint32(end[zipDirectoryAt:]))
	return disk == len(posts)-1 && directoryDisk <= disk && directory < posts[directoryDisk].size
}

func (f *FileGroup) takeVolumes(posts []claimedPost, spare []contentResult) []int {
	f.Files = make([]manifest.File, 0, len(posts))
	var claimed []int
	for i, post := range posts {
		switch {
		case f.Type == storage.NZBFileTypeSevenZip:
			post.file.Filename = fmt.Sprintf("%s.7z.%03d", f.BaseName, i+1)
		case i == len(posts)-1:
			post.file.Filename = f.BaseName + ".zip"
		default:
			post.file.Filename = fmt.Sprintf("%s.z%02d", f.BaseName, i+1)
		}
		if post.spare == noSpare {
			f.Files = append(f.Files, post.file)
			continue
		}
		result := spare[post.spare]
		result.file, result.actualFilename = post.file, post.file.Filename
		f.add(result)
		claimed = append(claimed, post.spare)
	}
	return claimed
}

// mergeObfuscatedRarGroups detects and merges RAR FileGroups that likely belong
// to the same multi-volume archive but couldn't be grouped due to obfuscated
// subjects/filenames.
//
// Obfuscation detection: When an NZB has random subjects (e.g., "yXIBWWn7qKVUVpS6")
// instead of descriptive filenames (e.g., "movie.part01.rar"), each RAR volume
// ends up in its own single-file group. This function merges those back together.
func (p *NZBParser) mergeObfuscatedRarGroups(groups map[string]*FileGroup) map[string]*FileGroup {
	// Collect all single-file RAR groups (potential obfuscation victims)
	var singleFileRarGroups []*FileGroup
	var otherGroups []*FileGroup
	keys := make(map[*FileGroup]string, len(groups))

	for key, group := range groups {
		keys[group] = key
		if group.Type == storage.NZBFileTypeRar && len(group.Files) == 1 {
			singleFileRarGroups = append(singleFileRarGroups, group)
		} else {
			otherGroups = append(otherGroups, group)
		}
	}
	sortFileGroups(singleFileRarGroups)
	sortFileGroups(otherGroups)

	// If we have multiple single-file RAR groups, this is likely obfuscation
	// Merge them into a single group
	if len(singleFileRarGroups) > 1 {
		if p.hasDeterminableDistinctRARGroups(singleFileRarGroups) {
			return groups
		}
		p.logger.Debug().
			Int("single_file_rar_groups", len(singleFileRarGroups)).
			Msg("Detected potential obfuscated RAR archive, merging groups")

		// Create a merged group using the first group as base
		mergedGroup := &FileGroup{
			BaseName:        singleFileRarGroups[0].BaseName,
			ActualFilename:  singleFileRarGroups[0].ActualFilename,
			Type:            storage.NZBFileTypeRar,
			Files:           make([]manifest.File, 0, len(singleFileRarGroups)),
			fileMeta:        make(map[string]filePartMeta),
			Groups:          make(map[string]struct{}),
			articleObserved: singleFileRarGroups[0].articleObserved,
		}

		// Merge all files from single-file RAR groups
		for _, group := range singleFileRarGroups {
			mergedGroup.articleObserved = mergedGroup.articleObserved || group.articleObserved
			mergedGroup.Files = append(mergedGroup.Files, group.Files...)
			maps.Copy(mergedGroup.fileMeta, group.fileMeta)
			for g := range group.Groups {
				mergedGroup.Groups[g] = struct{}{}
			}
		}

		// Sort merged files by their NZB file Number (index in original NZB)
		// This preserves upload order which typically matches volume order
		// for multi-volume RAR archives uploaded sequentially
		sort.Slice(mergedGroup.Files, func(i, j int) bool {
			// Use the NZB file Number field which represents order in NZB
			return mergedGroup.Files[i].Number < mergedGroup.Files[j].Number
		})

		// Rebuild the groups map with the merged group
		mergedGroup.key = singleFileRarGroups[0].key
		result := make(map[string]*FileGroup)
		result[keys[singleFileRarGroups[0]]] = mergedGroup
		for _, group := range otherGroups {
			result[keys[group]] = group
		}

		p.logger.Info().
			Int("merged_files", len(mergedGroup.Files)).
			Str("group_name", mergedGroup.BaseName).
			Msg("Merged obfuscated RAR groups into single group")

		return result
	}

	// No merging needed
	return groups
}

// hasDeterminableDistinctRARGroups prevents the obfuscation fallback from
// combining clearly named standalone archives. Truly obfuscated names remain
// mergeable because their family cannot be determined from the NZB/yEnc name.
func (p *NZBParser) hasDeterminableDistinctRARGroups(groups []*FileGroup) bool {
	families := make(map[string]struct{})
	reliable := 0
	for _, group := range groups {
		name := group.Files[0].Filename
		if p.detectFileType(name) != storage.NZBFileTypeRar {
			continue
		}
		family := p.getBaseFilename(name)
		if family == "" || likelyObfuscatedBase(family) {
			continue
		}
		reliable++
		families[strings.ToLower(family)] = struct{}{}
	}
	// More than one readable family is definitely unrelated. A mixture of a
	// readable archive and opaque names is also insufficient evidence to join.
	return len(families) > 1 || (reliable > 0 && reliable < len(groups))
}

func likelyObfuscatedBase(name string) bool {
	name = strings.Trim(name, `" -`)
	if len(name) < 12 || strings.ContainsAny(name, " ._[](){}") {
		return false
	}
	letters, digits, upper, lower := 0, 0, 0, 0
	for _, r := range name {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r >= 'A' && r <= 'Z':
			letters++
			upper++
		case r >= 'a' && r <= 'z':
			letters++
			lower++
		default:
			return false
		}
	}
	return letters+digits == len(name) && (digits > 0 || (upper > 0 && lower > 0))
}
