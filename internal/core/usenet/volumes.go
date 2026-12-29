package usenet

import (
	"context"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

type volumeSet struct {
	layout  *layout
	volumes []archive.Volume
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

func (r *run) volumeHeads(ctx context.Context, ev *evidence, c *candidate) ([]*Article, int) {
	reference := referenceVolume(c.files)
	heads := make([]*Article, len(c.files))
	each(len(c.files), func(int) { ev.panicked(c.label()) }, func(i int) {
		file := c.files[i]
		needed := i == reference || i == len(c.files)-1 || file.head != nil ||
			len(file.segments) != len(c.files[reference].segments)
		if !needed {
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
	if _, _, failed := ev.failure(); failed || heads[reference] == nil {
		return volumeSet{}, false
	}
	set := volumeSet{layout: &layout{}}
	for i, file := range c.files {
		head := heads[i]
		if head == nil {
			head = heads[reference]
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
	r.statLast(ctx, ev, c.files[len(c.files)-1].postedFile)
	_, _, failed := ev.failure()
	return set, !failed
}
