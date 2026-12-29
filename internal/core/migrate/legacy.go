package migrate

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
)

type message interface {
	fields() map[int32]any
}

type legacyEntry struct {
	protocol, infoHash, name, originalFilename string
	size, bytes                                int64
	magnet                                     string
	isDownloading                              bool
	sizeDownloaded                             int64
	activeProvider                             string
	providers                                  map[string]*legacyPlacement
	files                                      map[string]*legacyFile
	state, status                              string
	progress                                   float64
	speed                                      int64
	seeders                                    int32
	isComplete, bad                            bool
	category                                   string
	tags                                       []string
	mountPath, savePath, contentPath           string
	addedOn, createdAt, updatedAt              int64
	completedAt                                int64
	hasCompletedAt                             bool
	importedAt                                 int64
	hasImportedAt                              bool
	action                                     string
	downloadUncached                           bool
	callbackURL                                string
	skipMultiSeason                            bool
	lastError                                  string
	errorCount                                 int32
	lastErrorTime                              int64
	hasLastErrorTime, manual                   bool
}

func (e *legacyEntry) fields() map[int32]any {
	return map[int32]any{
		1: &e.protocol, 2: &e.infoHash, 3: &e.name, 4: &e.originalFilename, 5: &e.size, 6: &e.bytes, 7: &e.magnet,
		8: &e.isDownloading, 9: &e.sizeDownloaded, 10: &e.activeProvider, 11: &e.providers, 12: &e.files,
		13: &e.state, 14: &e.status, 15: &e.progress, 16: &e.speed, 17: &e.seeders, 18: &e.isComplete, 19: &e.bad,
		20: &e.category, 21: &e.tags, 22: &e.mountPath, 23: &e.savePath, 24: &e.contentPath, 25: &e.addedOn,
		26: &e.createdAt, 27: &e.updatedAt, 28: &e.completedAt, 29: &e.hasCompletedAt, 30: &e.importedAt,
		31: &e.hasImportedAt, 32: &e.action, 33: &e.downloadUncached, 34: &e.callbackURL, 35: &e.skipMultiSeason,
		36: &e.lastError, 37: &e.errorCount, 38: &e.lastErrorTime, 39: &e.hasLastErrorTime, 40: &e.manual,
	}
}

type legacyFile struct {
	name, path             string
	addedOn, size          int64
	rangeStart, rangeEnd   int64
	hasByteRange, deletion bool
	infoHash, id           string
}

func (f *legacyFile) fields() map[int32]any {
	return map[int32]any{
		1: &f.name, 2: &f.path, 3: &f.addedOn, 4: &f.size, 5: &f.rangeStart, 6: &f.rangeEnd, 7: &f.hasByteRange,
		8: &f.deletion, 9: &f.infoHash, 10: &f.id,
	}
}

type legacyProviderFile struct {
	id, link, path string
}

func (f *legacyProviderFile) fields() map[int32]any {
	return map[int32]any{1: &f.id, 2: &f.link, 3: &f.path}
}

type legacyPlacement struct {
	provider, id       string
	addedAt, removedAt int64
	hasRemovedAt       bool
	status             string
	progress           float64
	files              map[string]*legacyProviderFile
	downloadedAt       int64
	hasDownloadedAt    bool
}

func (p *legacyPlacement) fields() map[int32]any {
	return map[int32]any{
		1: &p.provider, 2: &p.id, 3: &p.addedAt, 4: &p.removedAt, 5: &p.hasRemovedAt, 6: &p.status, 7: &p.progress,
		8: &p.files, 9: &p.downloadedAt, 10: &p.hasDownloadedAt,
	}
}

type mapPair struct {
	key    string
	values [][]byte
}

func (m *mapPair) fields() map[int32]any {
	return map[int32]any{1: &m.key, 2: &m.values}
}

func decode(data []byte, into message) error {
	fields := into.fields()
	for len(data) > 0 {
		number, kind, tagLength := protowire.ConsumeTag(data)
		if tagLength < 0 {
			return protowire.ParseError(tagLength)
		}
		if number > protowire.MaxValidNumber {
			return fmt.Errorf("field number %d is out of range", number)
		}
		data = data[tagLength:]
		valueLength := protowire.ConsumeFieldValue(number, kind, data)
		if valueLength < 0 {
			return protowire.ParseError(valueLength)
		}
		if err := assign(fields[int32(number)], kind, data[:valueLength]); err != nil {
			return fmt.Errorf("field %d: %w", number, err)
		}
		data = data[valueLength:]
	}
	return nil
}

func assign(target any, kind protowire.Type, value []byte) error {
	switch kind {
	case protowire.VarintType:
		number, _ := protowire.ConsumeVarint(value)
		return assignNumber(target, number)
	case protowire.Fixed64Type:
		bits, _ := protowire.ConsumeFixed64(value)
		if float, ok := target.(*float64); ok {
			*float = math.Float64frombits(bits)
		}
	case protowire.BytesType:
		content, _ := protowire.ConsumeBytes(value)
		return assignBytes(target, content)
	case protowire.Fixed32Type, protowire.StartGroupType, protowire.EndGroupType:
	}
	return nil
}

func assignNumber(target any, number uint64) error {
	switch field := target.(type) {
	case *int64, *int32:
		var word [8]byte
		binary.LittleEndian.PutUint64(word[:], number)
		_, err := binary.Decode(word[:], binary.LittleEndian, field)
		return err
	case *bool:
		*field = protowire.DecodeBool(number)
	}
	return nil
}

func assignBytes(target any, content []byte) error {
	switch field := target.(type) {
	case *[][]byte:
		*field = append(*field, content)
	case *string:
		return assignText(field, content)
	case *[]string:
		var text string
		if err := assignText(&text, content); err != nil {
			return err
		}
		*field = append(*field, text)
	case *map[string]*legacyPlacement:
		return assignPair(field, content)
	case *map[string]*legacyFile:
		return assignPair(field, content)
	case *map[string]*legacyProviderFile:
		return assignPair(field, content)
	}
	return nil
}

func assignText(field *string, content []byte) error {
	if !utf8.Valid(content) {
		return errors.New("text is not valid UTF-8")
	}
	*field = string(content)
	return nil
}

func assignPair[T any, P interface {
	*T
	message
}](field *map[string]P, content []byte) error {
	var pair mapPair
	if err := decode(content, &pair); err != nil {
		return err
	}
	value := P(new(T))
	for _, chunk := range pair.values {
		if err := decode(chunk, value); err != nil {
			return fmt.Errorf("entry %q: %w", pair.key, err)
		}
	}
	if *field == nil {
		*field = map[string]P{}
	}
	(*field)[pair.key] = value
	return nil
}
