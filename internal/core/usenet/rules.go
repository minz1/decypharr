package usenet

import (
	"errors"
	"slices"
	"strings"

	"github.com/sirrobot01/decypharr/internal/config"
)

type Rules struct {
	Allowed      []string
	Denied       []string
	MinSize      int64
	MaxSize      int64
	AllowSamples bool
}

const (
	refusedSample    = "sample"
	refusedExtension = "extension not allowed"
	refusedSize      = "size outside the limits"
)

func (r Rules) refusal(name string, size int64) string {
	ext := extension(name)
	switch {
	case r.skipsSample(name):
		return refusedSample
	case !listed(r.Allowed, ext) || listed(r.Denied, ext):
		return refusedExtension
	case size > 0 && (size < r.MinSize || r.MaxSize > 0 && size > r.MaxSize):
		return refusedSize
	}
	return ""
}

func (r Rules) knows(ext string) bool { return listed(r.Allowed, ext) || listed(r.Denied, ext) }

func (r Rules) skipsSample(name string) bool { return !r.AllowSamples && sampleName(name) }

func listed(extensions []string, ext string) bool {
	return ext != "" && slices.ContainsFunc(extensions, func(entry string) bool {
		return strings.EqualFold(strings.TrimPrefix(entry, "."), ext)
	})
}

func sampleName(name string) bool {
	return errors.Is((&config.Config{}).ValidateFileAllowed(name, 0), config.ErrFileIsSample)
}
