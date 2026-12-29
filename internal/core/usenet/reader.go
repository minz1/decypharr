package usenet

import (
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

type articleReader struct {
	ctx      context.Context
	session  *session
	evidence *evidence
	layout   *layout
	label    string

	mu  sync.Mutex
	cut int64
}

func (a *articleReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative archive read offset %d", off)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= a.layout.size() {
		return 0, io.EOF
	}
	first := a.layout.at(off)
	last := a.layout.at(min(off+int64(len(p)), a.layout.size()) - 1)
	bodies := make([][]byte, last-first+1)
	errs := make([]error, len(bodies))
	each(len(bodies), func(int) { a.evidence.panicked(a.label) }, func(i int) {
		bodies[i], errs[i] = a.body(first + i)
	})
	read := 0
	for i, body := range bodies {
		if errs[i] != nil || body == nil {
			return read, fmt.Errorf("read article %d of %s: %w", first+i, a.label, errs[i])
		}
		start := a.layout.ends[first+i] - a.layout.segments[first+i].Bytes
		read += copy(p[read:], body[off+int64(read)-start:])
	}
	if read != len(p) {
		return read, io.EOF
	}
	return read, nil
}

func (a *articleReader) unreadable(offset int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cut = min(a.cut, offset)
}

func (a *articleReader) body(index int) ([]byte, error) {
	segment := a.layout.segments[index]
	article, answer, err := a.session.fetch(a.ctx, segment.MessageID)
	if !a.evidence.answered(answer, err, a.label) {
		a.unreadable(a.layout.ends[index] - segment.Bytes)
		return nil, fmt.Errorf("article %s is unavailable: %w", segment.MessageID, err)
	}
	if int64(len(article.Data)) != segment.Bytes || !placedAt(article, segment.StartOffset) {
		a.evidence.misplaced(a.label)
		return nil, fmt.Errorf("article %s is not where the NZB layout puts it", segment.MessageID)
	}
	return article.Data, nil
}

func placedAt(article Article, offset int64) bool {
	begin := max(article.Meta.Begin, 1) - 1
	return begin == offset || begin == 0
}

type spanReader struct {
	base  io.ReaderAt
	spans []archive.Range
}

func (s spanReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative archive read offset %d", off)
	}
	read := 0
	for _, span := range s.spans {
		if read == len(p) {
			return read, nil
		}
		if off >= span.Length {
			off -= span.Length
			continue
		}
		part := p[read : read+int(min(int64(len(p)-read), span.Length-off))]
		if err := archive.ReadFull(s.base, part, span.Offset+off); err != nil {
			return read, err
		}
		read, off = read+len(part), 0
	}
	if read != len(p) {
		return read, io.EOF
	}
	return read, nil
}
