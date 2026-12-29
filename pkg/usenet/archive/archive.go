package archive

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
)

type Volume struct {
	Name string
	Size int64
}

type Range struct {
	Offset int64
	Length int64
}

type AES struct {
	Key []byte
	IV  []byte
}

type Entry struct {
	Path      string
	Size      int64
	Ranges    []Range
	Stored    bool
	Encrypted bool
	AES       *AES
	Refused   bool
	Verified  bool
	CRC       *uint32
}

func (e Entry) Streamable() bool {
	return e.Stored && (!e.Encrypted || e.AES != nil)
}

type Fault uint8

const (
	FaultNone Fault = iota
	FaultFormat
	FaultPassword
	FaultBroken
)

type Error struct {
	fault Fault
	text  string
}

func (e *Error) Error() string { return e.text }

func Fail(fault Fault, format string, args ...any) error {
	return &Error{fault: fault, text: fmt.Sprintf(format, args...)}
}

func FaultOf(err error) Fault {
	if fault, ok := errors.AsType[*Error](err); ok {
		return fault.fault
	}
	return FaultNone
}

func First(errs []error) error {
	var first error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if FaultOf(err) == FaultNone {
			return err
		}
		if first == nil {
			first = err
		}
	}
	return first
}

func Starts(vols []Volume) ([]int64, int64, error) {
	starts := make([]int64, len(vols))
	var total int64
	for i, v := range vols {
		if v.Size < 0 || total > math.MaxInt64-v.Size {
			return nil, 0, Fail(FaultFormat, "bad size %d for volume %q", v.Size, v.Name)
		}
		starts[i] = total
		total += v.Size
	}
	return starts, total, nil
}

func ReadFull(r io.ReaderAt, buf []byte, off int64) error {
	n, err := r.ReadAt(buf, off)
	if n == len(buf) {
		return nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("read %d bytes at %d: %w", len(buf), off, err)
}

func Int64(v uint64) (int64, bool) {
	if v > math.MaxInt64 {
		return 0, false
	}
	return int64(v), true
}

const scanChunk = 64 << 10

func Scan(r io.ReaderAt, limit int64, magic []byte, found func(off int64) (bool, error)) (int64, error) {
	overlap := int64(len(magic) - 1)
	for base := int64(0); base+overlap < limit; base += scanChunk {
		buf := make([]byte, min(scanChunk+overlap, limit-base))
		if err := ReadFull(r, buf, base); err != nil {
			return -1, err
		}
		for at := 0; ; at++ {
			next := bytes.Index(buf[at:], magic)
			if next < 0 {
				break
			}
			at += next
			ok, err := found(base + int64(at))
			if err != nil {
				return -1, err
			}
			if ok {
				return base + int64(at), nil
			}
		}
	}
	return -1, nil
}
