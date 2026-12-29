package migrate

import (
	"errors"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/sirrobot01/decypharr/internal/core/migrate/legacytest"
)

func sample(t *testing.T, descriptor protoreflect.MessageDescriptor) legacytest.Fields {
	t.Helper()
	out := legacytest.Fields{}
	for i := range descriptor.Fields().Len() {
		field := descriptor.Fields().Get(i)
		number := int64(field.Number())
		var value any
		switch {
		case field.IsMap():
			value = map[string]legacytest.Fields{"key": sample(t, field.MapValue().Message())}
		case field.IsList():
			value = []string{"first", "second"}
		case field.Kind() == protoreflect.StringKind:
			value = "text of " + string(field.Name())
		case field.Kind() == protoreflect.Int64Kind:
			value = -number * 1_000_003
		case field.Kind() == protoreflect.Int32Kind:
			value = int32(-number)
		case field.Kind() == protoreflect.BoolKind:
			value = true
		case field.Kind() == protoreflect.DoubleKind:
			value = float64(number) + 0.25
		default:
			t.Fatalf("field %s has the kind %v this test does not sample", field.Name(), field.Kind())
		}
		out[string(field.Name())] = value
	}
	return out
}

func compareFields(
	t *testing.T, descriptor protoreflect.MessageDescriptor, got message, want legacytest.Fields,
) {
	t.Helper()
	targets := got.fields()
	if len(targets) != descriptor.Fields().Len() {
		t.Errorf("%s: the decoder knows %d fields, the schema has %d",
			descriptor.Name(), len(targets), descriptor.Fields().Len())
	}
	for i := range descriptor.Fields().Len() {
		field := descriptor.Fields().Get(i)
		target, known := targets[int32(field.Number())]
		if !known {
			t.Errorf("%s: field %d %s is not decoded", descriptor.Name(), field.Number(), field.Name())
			continue
		}
		expected := want[string(field.Name())]
		if field.IsMap() {
			held := reflect.ValueOf(target).Elem()
			sub := expected.(map[string]legacytest.Fields)
			value := held.MapIndex(reflect.ValueOf("key"))
			if held.Len() != 1 || !value.IsValid() {
				t.Fatalf("%s.%s holds %d entries", descriptor.Name(), field.Name(), held.Len())
			}
			nested, ok := reflect.TypeAssert[message](value)
			if !ok {
				t.Fatalf("%s.%s holds %T", descriptor.Name(), field.Name(), value.Interface())
			}
			compareFields(t, field.MapValue().Message(), nested, sub["key"])
			continue
		}
		actual := reflect.ValueOf(target).Elem().Interface()
		if !reflect.DeepEqual(actual, expected) {
			t.Errorf("%s: field %d %s = %v, want %v",
				descriptor.Name(), field.Number(), field.Name(), actual, expected)
		}
	}
}

func TestDecoderMatchesEveryFieldOfTheLegacySchema(t *testing.T) {
	t.Parallel()
	for name, empty := range map[string]func() message{
		"EntryProto":         func() message { return &legacyEntry{} },
		"ProviderEntryProto": func() message { return &legacyPlacement{} },
		"FileProto":          func() message { return &legacyFile{} },
		"ProviderFileProto":  func() message { return &legacyProviderFile{} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			descriptor := legacytest.Message(t, name)
			want := sample(t, descriptor)
			got := empty()
			if err := decode(legacytest.Marshal(t, name, want), got); err != nil {
				t.Fatal(err)
			}
			compareFields(t, descriptor, got, want)
		})
	}
}

func TestSchemaCopyMatchesTheLegacyPackage(t *testing.T) {
	t.Parallel()
	original, err := os.ReadFile("../../../pkg/storage/storage.proto")
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("pkg/storage is gone; the copy is the record of the legacy schema")
	}
	if err != nil {
		t.Fatal(err)
	}
	if string(original) != legacytest.Proto() {
		t.Error("legacytest/storage.proto differs from pkg/storage/storage.proto")
	}
}

func TestDecoderSkipsFieldsItDoesNotKnow(t *testing.T) {
	t.Parallel()
	data := legacytest.Marshal(t, "EntryProto", legacytest.Fields{"name": "kept", "tags": []string{"a"}})
	data = protowire.AppendTag(data, 1000, protowire.BytesType)
	data = protowire.AppendBytes(data, []byte(`{"phase":"complete"}`))
	data = protowire.AppendTag(data, 1001, protowire.VarintType)
	data = protowire.AppendVarint(data, 7)
	data = protowire.AppendTag(data, 1002, protowire.Fixed32Type)
	data = protowire.AppendFixed32(data, 7)
	var got legacyEntry
	if err := decode(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.name != "kept" || !slices.Equal(got.tags, []string{"a"}) {
		t.Errorf("decoded %q %v", got.name, got.tags)
	}
}

func TestDecoderRefusesDamagedRecords(t *testing.T) {
	t.Parallel()
	whole := legacytest.Marshal(t, "EntryProto", legacytest.Fields{
		"providers": map[string]legacytest.Fields{"rd": {"provider": "rd"}},
	})
	invalidText := protowire.AppendBytes(protowire.AppendTag(nil, 3, protowire.BytesType), []byte{0xff})
	for name, data := range map[string][]byte{
		"truncated":     whole[:len(whole)-1],
		"bad tag":       {0x00},
		"invalid utf-8": invalidText,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := decode(data, &legacyEntry{}); err == nil {
				t.Error("decoded a damaged record")
			}
		})
	}
}
