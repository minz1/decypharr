package rar

import (
	"encoding/binary"
	"io"
	"slices"
	"sync"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const readChunk = 4 << 10

type cursor struct {
	r          io.ReaderAt
	base, size int64
	buf        []byte
	at         int64
}

func (c *cursor) bytes(off int64, n int) ([]byte, error) {
	if off >= c.at && off+int64(n) <= c.at+int64(len(c.buf)) {
		return c.buf[off-c.at:][:n], nil
	}
	if off < 0 || int64(n) > c.size-off {
		return nil, archive.Fail(archive.FaultFormat, "header at %d runs past the volume end", off)
	}
	want := int(max(int64(n), min(readChunk, c.size-off)))
	c.buf = slices.Grow(c.buf[:0], want)[:want]
	if err := archive.ReadFull(c.r, c.buf, c.base+off); err != nil {
		c.buf = c.buf[:0]
		return nil, err
	}
	c.at = off
	return c.buf[:n], nil
}

func (c *cursor) clamp(data uint64, end int64) (int64, bool) {
	size, ok := archive.Int64(data)
	if !ok || size > c.size-end {
		return c.size - end, false
	}
	return size, true
}

type fields struct {
	b   []byte
	bad bool
}

func (f *fields) uvarint() uint64 {
	v, n := binary.Uvarint(f.b)
	if n <= 0 {
		f.b, f.bad = nil, true
		return 0
	}
	f.b = f.b[n:]
	return v
}

func (f *fields) next(n uint64) []byte {
	if n > uint64(len(f.b)) {
		f.b, f.bad = nil, true
		return nil
	}
	b := f.b[:n]
	f.b = f.b[n:]
	return b
}

type memo[K comparable, V any] struct {
	mu    sync.Mutex
	calls map[K]func() V
}

func (m *memo[K, V]) get(key K, derive func() V) V {
	m.mu.Lock()
	call, ok := m.calls[key]
	if !ok {
		if m.calls == nil {
			m.calls = map[K]func() V{}
		}
		call = sync.OnceValue(derive)
		m.calls[key] = call
	}
	m.mu.Unlock()
	return call()
}

type key5 struct {
	salt [salt5Size]byte
	kdf  int
}

func (l *lister) derive5(salt []byte, kdf int) *crypto.DerivedKeys {
	key := key5{kdf: kdf}
	copy(key.salt[:], salt)
	return l.keys5.get(key, func() *crypto.DerivedKeys {
		return crypto.DeriveKeys([]byte(l.password), key.salt[:], kdf)
	})
}

func (l *lister) derive4(salt [salt4Size]byte) archive.AES {
	return l.keys4.get(salt, func() archive.AES {
		key, iv := crypto.RAR3Key(l.password, salt[:])
		return archive.AES{Key: key, IV: iv}
	})
}

func padToBlock(n int) int {
	return (n + crypto.BlockSize - 1) / crypto.BlockSize * crypto.BlockSize
}
