package migrate

import (
	"math"
	"reflect"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/sirrobot01/decypharr/internal/core/migrate/legacytest"
)

func bytesField(number protowire.Number, content ...[]byte) []byte {
	var joined []byte
	for _, part := range content {
		joined = append(joined, part...)
	}
	return protowire.AppendBytes(protowire.AppendTag(nil, number, protowire.BytesType), joined)
}

func textField(number protowire.Number, text string) []byte { return bytesField(number, []byte(text)) }

func varintField(number protowire.Number, value uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, number, protowire.VarintType), value)
}

func edgeEncodings() map[string][]byte {
	join := func(parts ...[]byte) []byte {
		var out []byte
		for _, part := range parts {
			out = append(out, part...)
		}
		return out
	}
	const providers, seeders, createdAt, errorCount = 11, 17, 26, 37
	link := bytesField(8, textField(1, "a"), bytesField(2, textField(2, "link")))
	path := bytesField(8, textField(1, "a"), bytesField(2, textField(3, "path")))
	return map[string][]byte{
		"value split within one map entry": bytesField(providers,
			textField(1, "rd"), bytesField(2, textField(1, "rd"), link),
			bytesField(2, textField(2, "torrent"), path)),
		"key repeated in the map": join(
			bytesField(providers, textField(1, "rd"), bytesField(2, textField(2, "first"), textField(1, "rd"))),
			bytesField(providers, textField(1, "rd"), bytesField(2, textField(2, "second")))),
		"map entry without a value": bytesField(providers, textField(1, "rd")),
		"int32 past its range": join(
			varintField(seeders, 1<<32+5), varintField(errorCount, math.MaxInt32+1)),
		"negative time":         varintField(createdAt, math.MaxUint64-4),
		"highest field number":  varintField(protowire.MaxValidNumber, 1),
		"field number too high": varintField(protowire.MaxValidNumber+1, 1),
		"wrong wire type":       join(textField(seeders, "x"), varintField(3, 9), textField(3, "name")),
		"large bool":            varintField(18, 1<<40),
		"invalid text in a map": bytesField(providers, textField(1, "\xff")),
		"truncated map entry":   bytesField(providers, []byte{0x12, 0x09}),
		"value completed by the next": bytesField(providers, textField(1, "rd"),
			bytesField(2, []byte{0x32, 0x04, 0x61}), bytesField(2, []byte{0x62, 0x63, 0x64})),
	}
}

func skipReferencePanic(t *testing.T) {
	if cause := recover(); cause != nil {
		t.Skipf("the reference decoder panicked: %v", cause)
	}
}

func reference(t *testing.T, data []byte) ([]byte, error) {
	t.Helper()
	defer skipReferencePanic(t)
	return legacytest.Canonical(t, "EntryProto", data)
}

func checkAgainstProtobuf(t *testing.T, data []byte) {
	t.Helper()
	canonical, referenceErr := reference(t, data)
	var got legacyEntry
	err := decode(data, &got)
	if referenceErr != nil {
		if err == nil {
			t.Errorf("accepted %x, which protobuf refuses: %v", data, referenceErr)
		}
		return
	}
	if err != nil {
		t.Errorf("refused %x, which protobuf accepts: %v", data, err)
		return
	}
	var want legacyEntry
	if err = decode(canonical, &want); err != nil {
		t.Fatal(err)
	}
	if !math.IsNaN(want.progress) && !reflect.DeepEqual(got, want) {
		t.Errorf("decoded %x as %+v, protobuf reads %+v", data, got, want)
	}
}

func FuzzDecoderAgreesWithProtobuf(f *testing.F) {
	for _, data := range edgeEncodings() {
		f.Add(data)
	}
	f.Fuzz(checkAgainstProtobuf)
}

func TestDecoderMergesAndTruncatesLikeProtobuf(t *testing.T) {
	t.Parallel()
	edges := edgeEncodings()
	for name, data := range edges {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checkAgainstProtobuf(t, data)
		})
	}
	var merged, narrow, early legacyEntry
	for name, into := range map[string]*legacyEntry{
		"value split within one map entry": &merged, "int32 past its range": &narrow, "negative time": &early,
	} {
		if err := decode(edges[name], into); err != nil {
			t.Fatal(err)
		}
	}
	held := merged.providers["rd"]
	if held.provider != "rd" || held.id != "torrent" || held.files["a"].path != "path" {
		t.Errorf("merged placement: %+v", held)
	}
	if narrow.seeders != 5 || narrow.errorCount != math.MinInt32 {
		t.Errorf("int32 fields: %d, %d", narrow.seeders, narrow.errorCount)
	}
	if early.createdAt != -5 {
		t.Errorf("negative time: %d", early.createdAt)
	}
}

func TestDecoderSkipsAMapKeyWithTheWrongWireType(t *testing.T) {
	t.Parallel()
	const providers = 11
	wrong := protowire.AppendFixed64(protowire.AppendTag(nil, 1, protowire.Fixed64Type), 7)
	var got legacyEntry
	if err := decode(bytesField(providers, textField(1, "rd"), wrong), &got); err != nil {
		t.Fatal(err)
	}
	if got.providers["rd"] == nil {
		t.Errorf("providers: %v", got.providers)
	}
}
