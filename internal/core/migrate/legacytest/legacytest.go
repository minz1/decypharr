package legacytest

import (
	_ "embed"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/sirrobot01/appendstore"

	"github.com/sirrobot01/decypharr/internal/kvstore"
)

//go:embed storage.proto
var schema string

const (
	Library = "entries.db"
	Queue   = "queue.db"

	packageName    = "storage"
	mapKeyNumber   = 1
	mapValueNumber = 2
)

type Fields map[string]any

type Record struct {
	Key    string
	Folder string
	Entry  Fields
}

func Proto() string { return schema }

func Message(tb testing.TB, name string) protoreflect.MessageDescriptor {
	tb.Helper()
	parsed, err := parse(schema)
	if err != nil {
		tb.Fatal(err)
	}
	file, err := protodesc.NewFile(parsed, nil)
	if err != nil {
		tb.Fatal(err)
	}
	found := file.Messages().ByName(protoreflect.Name(name))
	if found == nil {
		tb.Fatalf("storage.proto has no message %s", name)
	}
	return found
}

func Marshal(tb testing.TB, name string, values Fields) []byte {
	tb.Helper()
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(build(tb, Message(tb, name), values))
	if err != nil {
		tb.Fatal(err)
	}
	return data
}

func Write(tb testing.TB, dir, name string, records ...Record) {
	tb.Helper()
	db, err := kvstore.Open(filepath.Join(dir, name), appendstore.Options{})
	if err != nil {
		tb.Fatal(err)
	}
	for _, record := range records {
		options := &appendstore.PutOptions{Attributes: map[string]string{"name": record.Folder}}
		if err = db.Put(record.Key, Marshal(tb, "EntryProto", record.Entry), options); err != nil {
			tb.Fatal(err)
		}
	}
	if err = db.Close(); err != nil {
		tb.Fatal(err)
	}
}

func build(tb testing.TB, descriptor protoreflect.MessageDescriptor, values Fields) *dynamicpb.Message {
	tb.Helper()
	out := dynamicpb.NewMessage(descriptor)
	for name, value := range values {
		field := descriptor.Fields().ByName(protoreflect.Name(name))
		if field == nil {
			tb.Fatalf("%s has no field %s", descriptor.Name(), name)
		}
		set(tb, out, field, value)
	}
	return out
}

func set(tb testing.TB, out *dynamicpb.Message, field protoreflect.FieldDescriptor, value any) {
	tb.Helper()
	switch held := value.(type) {
	case map[string]Fields:
		entries := out.Mutable(field).Map()
		for key, sub := range held {
			message := build(tb, field.MapValue().Message(), sub)
			entries.Set(protoreflect.ValueOfString(key).MapKey(), protoreflect.ValueOfMessage(message))
		}
	case []string:
		list := out.Mutable(field).List()
		for _, text := range held {
			list.Append(protoreflect.ValueOfString(text))
		}
	default:
		out.Set(field, protoreflect.ValueOf(held))
	}
}

func parse(text string) (*descriptorpb.FileDescriptorProto, error) {
	declaration := regexp.MustCompile(
		`^(repeated\s+)?(?:map<\s*string\s*,\s*(\w+)\s*>|(\w+))\s+(\w+)\s*=\s*(\d+)\s*;$`)
	out := &descriptorpb.FileDescriptorProto{
		Name: new("storage.proto"), Package: new(packageName), Syntax: new("proto3"),
	}
	var current *descriptorpb.DescriptorProto
	for line := range strings.Lines(text) {
		line, _, _ = strings.Cut(line, "//")
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "message "):
			current = &descriptorpb.DescriptorProto{Name: new(strings.Fields(line)[1])}
		case line == "}" && current != nil:
			out.MessageType = append(out.MessageType, current)
			current = nil
		case current != nil && line != "":
			parts := declaration.FindStringSubmatch(line)
			if parts == nil {
				return nil, fmt.Errorf("unreadable field %q", line)
			}
			number, convErr := strconv.ParseInt(parts[5], 10, 32)
			if convErr != nil {
				return nil, convErr
			}
			declare(current, parts[4], int32(number), parts[1] != "", parts[2], parts[3])
		}
	}
	return out, nil
}

func declare(
	message *descriptorpb.DescriptorProto, name string, number int32, repeated bool, mapValue, kind string,
) {
	if mapValue != "" {
		entry := &descriptorpb.DescriptorProto{
			Name: new(camel(name) + "Entry"),
			Field: []*descriptorpb.FieldDescriptorProto{
				field("key", mapKeyNumber, "string"),
				field("value", mapValueNumber, mapValue),
			},
			Options: &descriptorpb.MessageOptions{MapEntry: new(true)},
		}
		message.NestedType = append(message.NestedType, entry)
		kind = message.GetName() + "." + entry.GetName()
		repeated = true
	}
	declared := field(name, number, kind)
	if repeated {
		declared.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
	}
	message.Field = append(message.Field, declared)
}

func field(name string, number int32, kind string) *descriptorpb.FieldDescriptorProto {
	out := &descriptorpb.FieldDescriptorProto{
		Name: new(name), Number: new(number), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
	}
	scalars := map[string]descriptorpb.FieldDescriptorProto_Type{
		"string": descriptorpb.FieldDescriptorProto_TYPE_STRING,
		"int64":  descriptorpb.FieldDescriptorProto_TYPE_INT64,
		"int32":  descriptorpb.FieldDescriptorProto_TYPE_INT32,
		"bool":   descriptorpb.FieldDescriptorProto_TYPE_BOOL,
		"double": descriptorpb.FieldDescriptorProto_TYPE_DOUBLE,
	}
	if scalar, ok := scalars[kind]; ok {
		out.Type = scalar.Enum()
		return out
	}
	out.Type = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum()
	out.TypeName = new("." + packageName + "." + kind)
	return out
}

func camel(name string) string {
	var out strings.Builder
	for part := range strings.SplitSeq(name, "_") {
		out.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return out.String()
}

func Canonical(tb testing.TB, name string, data []byte) ([]byte, error) {
	tb.Helper()
	message := dynamicpb.NewMessage(Message(tb, name))
	if err := proto.Unmarshal(data, message); err != nil {
		return nil, err
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(message)
}
