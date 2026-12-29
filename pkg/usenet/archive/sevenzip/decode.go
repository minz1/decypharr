package sevenzip

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
	"slices"

	"github.com/ulikunitz/xz/lzma"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	methodCopy  = 0x00
	methodLZMA2 = 0x21
	methodLZMA  = 0x030101
	methodAES   = 0x06f10701

	lzmaPropsSize    = 5
	dictPropMax      = 40
	dictExponentBase = 11
	dictMantissa     = 2

	maxKDFCycles = 24
	cyclesMask   = 0x3f
	saltSizeBit  = 7
	ivSizeBit    = 6
	nibble       = 4
	nibbleMask   = 0x0f
	aesPropsHead = 2
)

func (l *lister) decodeHeader(s *streams) ([]byte, error) {
	if len(s.folders) != 1 || len(s.packSizes) != 1 {
		return nil, archive.Fail(archive.FaultFormat, "unsupported encoded header layout")
	}
	f := &s.folders[0]
	chain, ok := f.chain()
	if !ok {
		return nil, archive.Fail(archive.FaultFormat, "unsupported encoded header coders")
	}
	pos, posFits := archive.Int64(s.packPos)
	size, sizeFits := archive.Int64(s.packSizes[0])
	room := l.total - startHeaderSize
	if !posFits || !sizeFits || pos > room || size > room-pos || size > maxHeaderSize {
		return nil, archive.Fail(archive.FaultFormat, "encoded header is past the end")
	}
	if slices.ContainsFunc(f.sizes, func(n uint64) bool { return n > maxHeaderSize }) {
		return nil, archive.Fail(archive.FaultFormat, "encoded header is too large")
	}
	data := make([]byte, size)
	if err := archive.ReadFull(l.r, data, l.base+startHeaderSize+pos); err != nil {
		return nil, err
	}
	for _, i := range slices.Backward(chain) {
		var err error
		if data, err = l.unpack(f.coders[i], data, f.sizes[i]); err != nil {
			return nil, err
		}
	}
	if f.digest.known {
		if crc32.ChecksumIEEE(data) != f.digest.crc {
			return nil, l.undecodable()
		}
		l.sealed, l.proven = false, l.proven || l.sealed
	}
	return data, nil
}

func (f *folder) chain() ([]int, bool) {
	if slices.ContainsFunc(f.coders, func(c coder) bool { return c.numIn != 1 || c.numOut != 1 }) {
		return nil, false
	}
	chain := []int{f.mainOut}
	for len(chain) < len(f.coders) {
		next := f.sourceOf(chain[len(chain)-1])
		if next < 0 {
			break
		}
		chain = append(chain, next)
	}
	return chain, len(f.packed) == 1 && chain[len(chain)-1] == f.packed[0]
}

func (l *lister) undecodable() error {
	if l.sealed {
		return l.unreadable()
	}
	return l.broken("encoded header is damaged")
}

func (l *lister) unpack(c coder, data []byte, want uint64) ([]byte, error) {
	var out []byte
	var err error
	switch c.method {
	case methodCopy:
		out = data
	case methodAES:
		if out, err = l.openSealed(c.props, data); err != nil {
			return nil, err
		}
	case methodLZMA:
		out, err = unpackLZMA(c.props, data, want)
	case methodLZMA2:
		out, err = unpackLZMA2(c.props, data, want)
	default:
		return nil, archive.Fail(archive.FaultFormat, "unsupported header method %#x", c.method)
	}
	if err != nil || uint64(len(out)) < want {
		return nil, l.undecodable()
	}
	return out[:want], nil
}

func (l *lister) openSealed(props, data []byte) ([]byte, error) {
	if l.keys.password == "" {
		return nil, archive.Fail(archive.FaultPassword, "header is encrypted: password required")
	}
	key, iv, ok := l.keys.derive(props)
	if !ok {
		return nil, archive.Fail(archive.FaultFormat, "unsupported header encryption")
	}
	if err := crypto.DecryptBlock(data, key, iv); err != nil {
		return nil, archive.Fail(archive.FaultFormat, "encrypted header: %v", err)
	}
	l.sealed = true
	return data, nil
}

func unpackLZMA(props, data []byte, want uint64) ([]byte, error) {
	if len(props) != lzmaPropsSize {
		return nil, archive.Fail(archive.FaultFormat, "bad LZMA properties")
	}
	head := binary.LittleEndian.AppendUint64(slices.Clone(props), want)
	r, err := lzma.NewReader(io.MultiReader(bytes.NewReader(head), bytes.NewReader(data)))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(r, maxHeaderSize))
}

func unpackLZMA2(props, data []byte, want uint64) ([]byte, error) {
	if len(props) != 1 || props[0] > dictPropMax {
		return nil, archive.Fail(archive.FaultFormat, "bad LZMA2 properties")
	}
	exponent := props[0]/dictMantissa + dictExponentBase
	dict := uint64(dictMantissa|props[0]&1) << exponent
	r, err := lzma.Reader2Config{
		DictCap: int(max(min(dict, want, maxHeaderSize), lzma.MinDictCap)),
	}.NewReader2(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(r, maxHeaderSize))
}

type keyring struct {
	password string
	keys     map[string][]byte
}

func (k *keyring) derive(props []byte) ([]byte, []byte, bool) {
	if len(props) == 0 || props[0]&cyclesMask > maxKDFCycles {
		return nil, nil, false
	}
	cycles := props[0] & cyclesMask
	iv := make([]byte, crypto.BlockSize)
	var salt []byte
	if props[0] != cycles {
		if len(props) < aesPropsHead {
			return nil, nil, false
		}
		saltSize := int(props[0]>>saltSizeBit) + int(props[1]>>nibble)
		ivSize := int(props[0]>>ivSizeBit&1) + int(props[1]&nibbleMask)
		rest := props[aesPropsHead:]
		if len(rest) < saltSize+ivSize {
			return nil, nil, false
		}
		salt = rest[:saltSize]
		copy(iv, rest[saltSize:saltSize+ivSize])
	}
	id := string(append([]byte{cycles}, salt...))
	key, ok := k.keys[id]
	if !ok {
		key = crypto.SevenZipKey(k.password, salt, 1<<cycles)
		if k.keys == nil {
			k.keys = map[string][]byte{}
		}
		k.keys[id] = key
	}
	return key, iv, true
}
