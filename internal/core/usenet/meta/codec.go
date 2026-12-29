package meta

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	codecMagicV2       = 0xB1
	messageIDsLiteral  = 1
	encoderConcurrency = 2
	encoderWindow      = 1 << 20
	maxFileBytes       = 128 << 20
	maxHeaderBytes     = 32 << 20
	maxBodyBytes       = 512 << 20
	maxFiles           = 1 << 16
	maxGroups          = 1024
	minFileRecord      = 14
	minSegmentRecord   = 6
	maxSegments        = 1 << 22
)

var errTooLarge = errors.New("larger than an NZB manifest may be")

type codec struct {
	enc    *zstd.Encoder
	header *zstd.Decoder
	body   *zstd.Decoder
}

func newCodec() (codec, error) {
	enc, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderConcurrency(encoderConcurrency),
		zstd.WithWindowSize(encoderWindow),
	)
	if err != nil {
		return codec{}, fmt.Errorf("create zstd encoder: %w", err)
	}
	header, err := newDecoder(maxHeaderBytes)
	if err != nil {
		return codec{}, errors.Join(err, enc.Close())
	}
	body, err := newDecoder(maxBodyBytes)
	if err != nil {
		header.Close()
		return codec{}, errors.Join(err, enc.Close())
	}
	return codec{enc: enc, header: header, body: body}, nil
}

func newDecoder(limit uint64) (*zstd.Decoder, error) {
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(0), zstd.WithDecoderMaxMemory(limit))
	if err != nil {
		return nil, fmt.Errorf("create zstd decoder: %w", err)
	}
	return decoder, nil
}

func (c codec) close() error {
	c.header.Close()
	c.body.Close()
	return c.enc.Close()
}

func (c codec) encode(manifest Manifest) ([]byte, error) {
	if len(manifest.Groups) > maxGroups {
		return nil, fmt.Errorf("%d groups: %w", len(manifest.Groups), errTooLarge)
	}
	segments := 0
	for _, file := range manifest.Files {
		if len(file.Groups) > maxGroups {
			return nil, fmt.Errorf("%d file groups: %w", len(file.Groups), errTooLarge)
		}
		segments += len(file.Segments)
	}
	if len(manifest.Files) > maxFiles || segments > maxSegments {
		return nil, fmt.Errorf("%d files and %d segments: %w", len(manifest.Files), segments, errTooLarge)
	}
	header := encodeHeader(manifest)
	columns, ids := encodeSegments(manifest.Files)
	if len(header) > maxHeaderBytes || max(len(columns), len(ids)) > maxBodyBytes {
		return nil, errTooLarge
	}

	packed := c.enc.EncodeAll(header, nil)
	out := binary.AppendUvarint([]byte{codecMagicV2}, uint64(len(packed)))
	out = append(out, packed...)
	packed = c.enc.EncodeAll(columns, nil)
	out = binary.AppendUvarint(out, uint64(len(packed)))
	out = append(out, packed...)
	if out = append(out, c.enc.EncodeAll(ids, nil)...); len(out) > maxFileBytes {
		return nil, errTooLarge
	}
	return out, nil
}

func encodeHeader(manifest Manifest) []byte {
	w := &byteWriter{}
	var never time.Time
	w.str(manifest.ID)
	w.str(manifest.Name)
	w.str(manifest.Title)
	w.str("")
	w.varint(manifest.TotalSize)
	w.varint(manifest.DatePosted.Unix())
	w.str("")
	w.strings(manifest.Groups)
	w.boolean(false)
	w.varint(never.Unix())
	w.varint(never.Unix())
	w.str("")
	w.f64(0)
	w.f64(0)
	w.varint(0)
	w.varint(0)
	w.varint(0)
	w.varint(never.Unix())
	w.boolean(false)
	w.str("")
	w.str("")
	w.str(manifest.Password)

	w.count(len(manifest.Files))
	for _, f := range manifest.Files {
		w.str(f.Name)
		w.str(f.InternalPath)
		w.varint(f.Size)
		w.varint(f.StartOffset)
		w.strings(f.Groups)
		w.str(string(f.Type))
		w.str(f.Password)
		w.boolean(f.Deleted)
		w.boolean(f.Stored)
		w.varint(f.SegmentSize)
		w.raw(f.EncryptionKey)
		w.raw(f.EncryptionIV)
		w.boolean(f.Encrypted)
		w.count(len(f.Segments))
	}
	w.uvarint(messageIDsLiteral)
	return w.buf
}

func segmentColumns() []func(*Segment) *int64 {
	return []func(*Segment) *int64{
		func(s *Segment) *int64 { return &s.Bytes },
		func(s *Segment) *int64 { return &s.StartOffset },
		func(s *Segment) *int64 { return &s.EndOffset },
		func(s *Segment) *int64 { return &s.SegmentDataStart },
	}
}

func encodeSegments(files []File) ([]byte, []byte) {
	var segments []*Segment
	for i := range files {
		for j := range files[i].Segments {
			segments = append(segments, &files[i].Segments[j])
		}
	}
	index := map[string]uint64{}
	var groups []string
	groupColumn := make([]uint64, len(segments))
	for i, segment := range segments {
		at, seen := index[segment.Group]
		if !seen {
			at = uint64(len(groups))
			index[segment.Group] = at
			groups = append(groups, segment.Group)
		}
		groupColumn[i] = at
	}

	columns := &byteWriter{}
	columns.strings(groups)
	for _, segment := range segments {
		columns.varint(int64(segment.Number))
	}
	for _, column := range segmentColumns() {
		for _, segment := range segments {
			columns.varint(*column(segment))
		}
	}
	for _, at := range groupColumn {
		columns.uvarint(at)
	}

	ids := &byteWriter{}
	for _, segment := range segments {
		ids.str(segment.MessageID)
	}
	return columns.buf, ids.buf
}

func splitRegions(data []byte) ([]byte, []byte, []byte, error) {
	if len(data) == 0 || data[0] != codecMagicV2 {
		return nil, nil, nil, errors.New("not a v2 manifest")
	}
	r := &byteReader{buf: data, pos: 1}
	header, segments := r.span(), r.span()
	if r.err != nil {
		return nil, nil, nil, r.err
	}
	return header, segments, data[r.pos:], nil
}

type decodedHeader struct {
	manifest Manifest
	counts   []int
	literal  bool
}

func (c codec) decode(data []byte) (Manifest, error) {
	header, columns, ids, err := splitRegions(data)
	if err != nil {
		return Manifest{}, err
	}
	if header, err = c.header.DecodeAll(header, nil); err != nil {
		return Manifest{}, fmt.Errorf("decompress header: %w", err)
	}
	decoded, err := decodeHeader(header)
	if err != nil {
		return Manifest{}, err
	}
	if columns, err = c.body.DecodeAll(columns, nil); err != nil {
		return Manifest{}, fmt.Errorf("decompress segment columns: %w", err)
	}
	if ids, err = c.body.DecodeAll(ids, nil); err != nil {
		return Manifest{}, fmt.Errorf("decompress message ids: %w", err)
	}
	if err = decodeSegments(decoded, columns, ids); err != nil {
		return Manifest{}, err
	}
	return decoded.manifest, nil
}

func decodeHeader(buf []byte) (decodedHeader, error) {
	r := &byteReader{buf: buf}
	var out decodedHeader
	manifest := &out.manifest
	manifest.ID = r.str()
	manifest.Name = r.str()
	manifest.Title = r.str()
	r.span()
	manifest.TotalSize = r.varint()
	manifest.DatePosted = r.time()
	r.span()
	manifest.Groups = r.strings(maxGroups)
	r.boolean()
	r.varint()
	r.varint()
	r.span()
	r.skip(float64Size + float64Size)
	r.varint()
	r.varint()
	r.varint()
	r.varint()
	r.boolean()
	r.span()
	r.span()
	manifest.Password = r.str()

	files := r.bounded(min(maxFiles, (len(r.buf)-r.pos)/minFileRecord), "file count")
	for range files {
		if r.err != nil {
			break
		}
		var file File
		out.counts = append(out.counts, decodeFile(r, &file))
		manifest.Files = append(manifest.Files, file)
	}
	if r.err != nil {
		return decodedHeader{}, r.err
	}
	out.literal = r.pos < len(r.buf) && r.uvarint() == messageIDsLiteral
	return out, r.err
}

func decodeFile(r *byteReader, f *File) int {
	f.Name = r.str()
	f.InternalPath = r.str()
	f.Size = r.varint()
	f.StartOffset = r.varint()
	f.Groups = r.strings(maxGroups)
	f.Type = FileType(r.str())
	f.Password = r.str()
	f.Deleted = r.boolean()
	f.Stored = r.boolean()
	f.SegmentSize = r.varint()
	f.EncryptionKey = r.bytes()
	f.EncryptionIV = r.bytes()
	f.Encrypted = r.boolean()
	return r.bounded(maxSegments, "segment count")
}

func decodeSegments(decoded decodedHeader, columns, ids []byte) error {
	total := 0
	limit := min(maxSegments, len(columns)/minSegmentRecord)
	for _, count := range decoded.counts {
		if total += count; total > limit {
			return fmt.Errorf("%d segments cannot fit %d column bytes", total, len(columns))
		}
	}
	segments := make([]Segment, total)
	r := &byteReader{buf: columns}
	groups := r.strings(total)
	for i := range segments {
		segments[i].Number = int(r.varint())
	}
	for _, column := range segmentColumns() {
		for i := range segments {
			*column(&segments[i]) = r.varint()
		}
	}
	for i := range segments {
		if at := r.bounded(len(groups)-1, "group index"); r.err == nil {
			segments[i].Group = groups[at]
		}
	}
	messageIDs := &byteReader{buf: ids}
	for i := range segments {
		segments[i].MessageID = messageIDs.str()
		if !decoded.literal {
			segments[i].MessageID = decodeEntities(segments[i].MessageID)
		}
	}
	if err := errors.Join(r.err, messageIDs.err); err != nil {
		return err
	}
	at := 0
	for i, count := range decoded.counts {
		decoded.manifest.Files[i].Segments = segments[at : at+count : at+count]
		at += count
	}
	return nil
}
