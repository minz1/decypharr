package parser

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

type refusal uint8

const (
	refusalNone refusal = iota
	refusalSample
	refusalExtension
	refusalSize
)

func (r refusal) String() string {
	switch r {
	case refusalNone:
		return "allowed"
	case refusalSample:
		return "sample name"
	case refusalExtension:
		return "refused extension"
	case refusalSize:
		return "refused size"
	}
	return "unknown refusal"
}

func (p *NZBParser) refusalOf(name string, size int64) (refusal, error) {
	if p.fileFilter == nil {
		return refusalNone, nil
	}
	err := p.fileFilter(name, size)
	switch {
	case err == nil:
		return refusalNone, nil
	case errors.Is(err, config.ErrFileIsSample):
		return refusalSample, err
	case errors.Is(err, config.ErrFileExtNotAllowed):
		return refusalExtension, err
	}
	return refusalSize, err
}

type nameInput interface {
	refusalBy(p *NZBParser) refusal
}

type unknownFileName struct{ name, nzbName string }

type mediaGroupNames struct {
	group   *FileGroup
	nzbName string
}

type otherGroupNames struct{ group *FileGroup }

type joinedGroupNames struct{ group *FileGroup }

func (p *NZBParser) nameRefusal(in nameInput) refusal { return in.refusalBy(p) }

func (p *NZBParser) nameDoubt(in nameInput, unit string) string {
	if refused := p.nameRefusal(in); refused != refusalNone {
		return fmt.Sprintf("%s: %q", refused, unit)
	}
	return ""
}

func (in unknownFileName) refusalBy(p *NZBParser) refusal {
	if p.sampleAmong(in.name, in.nzbName, in.nzbName+".mkv") {
		return refusalSample
	}
	stem := in.name
	for numericExtension(filepath.Ext(stem)) {
		stem = strings.TrimSuffix(stem, filepath.Ext(stem))
	}
	kind := p.detectFileType(stem)
	if kind == storage.NZBFileTypeRar || kind == storage.NZBFileTypeZip || filepath.Ext(stem) == "" {
		return refusalNone
	}
	return p.refusedAtSomeSize(stem)
}

func (in mediaGroupNames) refusalBy(p *NZBParser) refusal {
	ext := cmp.Or(determineExtension(in.group), filepath.Ext(in.group.ActualFilename))
	names := append(in.group.names(), in.group.BaseName+ext, soleOutputName(in.nzbName, ext))
	for _, name := range names {
		if name == "" {
			continue
		}
		if refused := p.refusedAtSomeSize(name); refused != refusalNone {
			return refused
		}
	}
	return refusalNone
}

func (in otherGroupNames) refusalBy(p *NZBParser) refusal {
	if p.sampleAmong(in.group.names()...) {
		return refusalSample
	}
	return refusalNone
}

func (in joinedGroupNames) refusalBy(p *NZBParser) refusal { return otherGroupNames(in).refusalBy(p) }

func (p *NZBParser) screenGroups(groups map[string]*FileGroup, nzbName string) {
	allowed := 0
	for _, group := range groups {
		group.doubt = p.nameDoubt(groupNames(group, nzbName), group.BaseName)
		if group.refused = p.outputRefusal(group); group.refused == refusalNone {
			allowed++
		}
	}
	if allowed > 0 {
		return
	}
	for _, group := range groups {
		group.refused = refusalNone
	}
}

func (p *NZBParser) outputRefusal(group *FileGroup) refusal {
	if isArchive(group.Type) {
		return refusalNone
	}
	if group.Type != storage.NZBFileTypeMedia {
		return p.nameRefusal(otherGroupNames{group})
	}
	ext := cmp.Or(determineExtension(group), filepath.Ext(group.ActualFilename))
	if ext == "" {
		return refusalNone
	}
	refused, _ := p.refusalOf(group.BaseName+ext, 0)
	return refused
}

func (p *NZBParser) isSampleArchive(group *FileGroup) bool {
	return isArchive(group.Type) && p.nameRefusal(otherGroupNames{group}) != refusalNone
}

func (p *NZBParser) sampleAmong(names ...string) bool {
	for _, name := range names {
		if name == "" {
			continue
		}
		if refused, _ := p.refusalOf(name, 0); refused == refusalSample {
			return true
		}
	}
	return false
}

func (p *NZBParser) refusedAtSomeSize(name string) refusal {
	for _, size := range []int64{1, math.MaxInt64} {
		if refused, _ := p.refusalOf(name, size); refused != refusalNone {
			return refused
		}
	}
	return refusalNone
}

func (f *FileGroup) names() []string {
	names := make([]string, 0, len(f.Files)+1)
	names = append(names, f.ActualFilename)
	for _, file := range f.Files {
		names = append(names, file.Filename)
	}
	return names
}

func numericExtension(ext string) bool {
	return len(ext) > 1 && strings.Trim(ext[1:], "0123456789") == ""
}

func soleOutputName(nzbName, fileExt string) string {
	if strings.EqualFold(filepath.Ext(nzbName), fileExt) {
		return nzbName
	}
	return nzbName + fileExt
}

func groupNames(group *FileGroup, nzbName string) nameInput {
	if group.Type == storage.NZBFileTypeMedia {
		return mediaGroupNames{group, nzbName}
	}
	return otherGroupNames{group}
}
