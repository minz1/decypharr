package usenet

import (
	"cmp"
	"context"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

type volumeSet struct {
	layout    *layout
	volumes   []archive.Volume
	truncated bool
}

func (s volumeSet) before(cut int64) []archive.Volume {
	var out []archive.Volume
	for _, volume := range s.volumes {
		if cut <= 0 {
			break
		}
		out = append(out, archive.Volume{Name: volume.Name, Size: min(volume.Size, cut)})
		cut -= volume.Size
	}
	return out
}

func referenceVolume(files []member) int {
	best := 0
	for i, file := range files {
		if len(file.segments) > len(files[best].segments) {
			best = i
		}
	}
	return best
}

func needsHead(files []member, reference, i int) bool {
	return i == reference || i == len(files)-1 || files[i].head != nil ||
		len(files[i].segments) != len(files[reference].segments)
}

func (r *run) volumeHeads(ctx context.Context, ev *evidence, c *candidate) ([]*Article, int) {
	reference := referenceVolume(c.files)
	heads := make([]*Article, len(c.files))
	each(len(c.files), func(int) { ev.panicked(c.label()) }, func(i int) {
		file := c.files[i]
		if !needsHead(c.files, reference, i) {
			return
		}
		if article, ok := r.article(ctx, ev, file.segments[0].MessageID, file.name); ok {
			heads[i] = &article
		}
	})
	return heads, reference
}

func (r *run) volumes(ctx context.Context, ev *evidence, c *candidate) (volumeSet, bool) {
	heads, reference := r.volumeHeads(ctx, ev, c)
	if heads[0] == nil {
		return volumeSet{}, false
	}
	set := volumeSet{layout: &layout{}}
	for i, file := range c.files {
		head := heads[i]
		if head == nil && needsHead(c.files, reference, i) {
			set.truncated = true
			break
		}
		if head == nil {
			head = cmp.Or(heads[reference], heads[0])
		}
		segments, ok := fileSegments(file.postedFile, partSizeOf(head.Meta))
		if ok && heads[i] != nil {
			ok = int64(len(head.Data)) == segments[0].Bytes && placedAt(*head, 0)
		}
		start := set.layout.size()
		if !ok || !set.layout.add(segments) {
			ev.misplaced(file.name)
			return volumeSet{}, false
		}
		set.volumes = append(set.volumes, archive.Volume{Name: file.name, Size: set.layout.size() - start})
	}
	return set, true
}
