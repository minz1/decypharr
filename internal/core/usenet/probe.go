package usenet

import (
	"context"

	"github.com/sirrobot01/decypharr/internal/core/usenet/gate"
	"github.com/sirrobot01/decypharr/internal/core/usenet/meta"
	"github.com/sirrobot01/decypharr/internal/nntp"
)

type run struct {
	session   *session
	rules     Rules
	passwords []string
}

type finding struct {
	candidate string
	gate      gate.Result
	answer    nntp.Answer
	files     []meta.File
	excluded  bool
}

func (c *candidate) passed(files ...meta.File) finding {
	return finding{candidate: c.label(), gate: gate.Pass(), answer: nntp.Found(), files: files}
}

func (c *candidate) rejected(reason string) finding {
	return finding{candidate: c.label(), gate: gate.Rejected(reason)}
}

func (c *candidate) blocked(result gate.Result, answer nntp.Answer) finding {
	if result.Status() == gate.StatusArticlesMissing && c.doubt != "" {
		return c.rejected("articles are missing but " + c.doubt)
	}
	return finding{candidate: c.label(), gate: result, answer: answer}
}

func (c *candidate) groups() []string {
	var out []string
	for _, file := range c.files {
		out = union(out, file.groups)
	}
	return out
}

func (r *run) probe(ctx context.Context, c *candidate) finding {
	if c.fault != "" {
		return c.rejected(c.fault)
	}
	switch c.kind {
	case KindPlain:
		return r.probePlain(ctx, c)
	case KindRAR, KindSevenZip, KindZIP:
		return r.probeArchive(ctx, c)
	case KindUnknown:
		return r.probeUnidentified(ctx, c)
	case KindPAR2, KindNFO:
	}
	return c.rejected("a service file reached the content gates")
}

func (r *run) article(ctx context.Context, ev *evidence, messageID, label string) (Article, bool) {
	article, answer, err := r.session.fetch(ctx, messageID)
	return article, ev.answered(answer, err, label)
}

func (r *run) statLast(ctx context.Context, ev *evidence, file *postedFile) {
	if len(file.segments) == 1 {
		return
	}
	answer, err := r.session.stat(ctx, file.segments[len(file.segments)-1].MessageID)
	ev.answered(answer, err, file.name)
}

func (r *run) probeUnidentified(ctx context.Context, c *candidate) finding {
	ev := &evidence{}
	if _, ok := r.article(ctx, ev, c.files[0].segments[0].MessageID, c.label()); ok {
		return c.blocked(gate.Incomplete("an unidentified file answered only on retry"), nntp.Failed())
	}
	result, answer, _ := ev.failure()
	return c.blocked(result, answer)
}

func (r *run) plainPart(ctx context.Context, ev *evidence, file *postedFile) []meta.Segment {
	article, ok := r.article(ctx, ev, file.segments[0].MessageID, file.name)
	if !ok {
		return nil
	}
	segments, ok := fileSegments(file, partSizeOf(article.Meta))
	if !ok || int64(len(article.Data)) != segments[0].Bytes || !placedAt(article, 0) {
		ev.misplaced(file.name)
		return nil
	}
	r.statLast(ctx, ev, file)
	return segments
}

func (r *run) probePlain(ctx context.Context, c *candidate) finding {
	ev := &evidence{}
	parts := make([][]meta.Segment, len(c.files))
	each(len(c.files), func(int) { ev.panicked(c.label()) }, func(i int) {
		parts[i] = r.plainPart(ctx, ev, c.files[i].postedFile)
	})
	if result, answer, failed := ev.failure(); failed {
		return c.blocked(result, answer)
	}
	file := meta.File{Name: c.name, Type: meta.TypeMedia, Groups: c.groups()}
	for _, part := range parts {
		for _, segment := range part {
			segment.StartOffset = file.Size
			segment.EndOffset = file.Size + segment.Bytes - 1
			file.Size += segment.Bytes
			file.Segments = append(file.Segments, segment)
		}
	}
	file.SegmentSize = file.Segments[0].Bytes
	return c.passed(file)
}
