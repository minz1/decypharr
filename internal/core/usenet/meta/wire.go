package meta

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const float64Size = 8

type byteWriter struct {
	buf []byte
}

func (w *byteWriter) uvarint(v uint64) { w.buf = binary.AppendUvarint(w.buf, v) }

func (w *byteWriter) count(n int) { w.uvarint(uint64(max(n, 0))) }

func (w *byteWriter) varint(v int64) { w.buf = binary.AppendVarint(w.buf, v) }

func (w *byteWriter) str(s string) {
	w.count(len(s))
	w.buf = append(w.buf, s...)
}

func (w *byteWriter) raw(b []byte) {
	w.count(len(b))
	w.buf = append(w.buf, b...)
}

func (w *byteWriter) strings(values []string) {
	w.count(len(values))
	for _, value := range values {
		w.str(value)
	}
}

func (w *byteWriter) boolean(b bool) {
	if b {
		w.buf = append(w.buf, 1)
		return
	}
	w.buf = append(w.buf, 0)
}

func (w *byteWriter) f64(f float64) {
	w.buf = binary.LittleEndian.AppendUint64(w.buf, math.Float64bits(f))
}

type byteReader struct {
	buf []byte
	pos int
	err error
}

func (r *byteReader) fail(what string) {
	if r.err == nil {
		r.err = errors.New(what + " at byte " + strconv.Itoa(r.pos))
	}
}

func (r *byteReader) uvarint() uint64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Uvarint(r.buf[r.pos:])
	if n <= 0 {
		r.fail("bad uvarint")
		return 0
	}
	r.pos += n
	return v
}

func (r *byteReader) varint() int64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Varint(r.buf[r.pos:])
	if n <= 0 {
		r.fail("bad varint")
		return 0
	}
	r.pos += n
	return v
}

func (r *byteReader) count() int {
	n := r.uvarint()
	if r.err != nil {
		return 0
	}
	remaining := len(r.buf) - r.pos
	if n > math.MaxInt32 || int(n) > remaining {
		r.fail(fmt.Sprintf("count %d exceeds the %d bytes left", n, remaining))
		return 0
	}
	return int(n)
}

func (r *byteReader) bounded(limit int, what string) int {
	n := r.uvarint()
	if r.err != nil {
		return 0
	}
	if n > math.MaxInt32 || int(n) > limit {
		r.fail(fmt.Sprintf("%s %d is above %d", what, n, limit))
		return 0
	}
	return int(n)
}

func (r *byteReader) span() []byte {
	n := r.count()
	if r.err != nil {
		return nil
	}
	b := r.buf[r.pos : r.pos+n]
	r.pos += n
	return b
}

func (r *byteReader) str() string { return string(r.span()) }

func (r *byteReader) strings(limit int) []string {
	n := r.count()
	if n > limit {
		r.fail(fmt.Sprintf("%d names are above %d", n, limit))
		return nil
	}
	var out []string
	for range n {
		if r.err != nil {
			break
		}
		out = append(out, r.str())
	}
	return out
}

func (r *byteReader) bytes() []byte {
	b := r.span()
	if len(b) == 0 {
		return nil
	}
	return append([]byte(nil), b...)
}

func (r *byteReader) boolean() bool {
	if r.err != nil {
		return false
	}
	if r.pos >= len(r.buf) {
		r.fail("missing bool")
		return false
	}
	b := r.buf[r.pos]
	r.pos++
	return b != 0
}

func (r *byteReader) skip(n int) {
	if r.err != nil {
		return
	}
	if len(r.buf)-r.pos < n {
		r.fail("short record")
		return
	}
	r.pos += n
}

func (r *byteReader) time() time.Time {
	at := time.Unix(r.varint(), 0)
	if at.IsZero() {
		return time.Time{}
	}
	return at.UTC()
}

func decodeEntities(text string) string {
	var out strings.Builder
	for {
		start := strings.IndexByte(text, '&')
		if start < 0 {
			break
		}
		length := strings.IndexByte(text[start:], ';')
		if length < 0 {
			break
		}
		decoded, ok := decodeEntity(text[start+1 : start+length])
		if !ok {
			out.WriteString(text[:start+1])
			text = text[start+1:]
			continue
		}
		out.WriteString(text[:start])
		out.WriteString(decoded)
		text = text[start+length+1:]
	}
	if out.Len() == 0 {
		return text
	}
	out.WriteString(text)
	return out.String()
}

func decodeEntity(name string) (string, bool) {
	switch name {
	case "amp":
		return "&", true
	case "lt":
		return "<", true
	case "gt":
		return ">", true
	case "quot":
		return `"`, true
	case "apos":
		return "'", true
	}
	digits, numeric := strings.CutPrefix(name, "#")
	if !numeric {
		return "", false
	}
	base := 10
	if hex, isHex := strings.CutPrefix(digits, "x"); isHex {
		digits, base = hex, 16
	}
	code, err := strconv.ParseUint(digits, base, 32)
	if err != nil || code == 0 || code > utf8.MaxRune {
		return "", false
	}
	return string(rune(code)), true
}
