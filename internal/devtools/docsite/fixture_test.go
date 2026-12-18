package docsite

import (
	"encoding/json"
	"os"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	// Registers the Mail Core descriptors that registryImage reads.
	_ "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
)

// repositoryRoot is the repository root, seen from this package.
const repositoryRoot = "../../.."

func fixtureLocation(path []int32, comment string) *descriptorpb.SourceCodeInfo_Location {
	return &descriptorpb.SourceCodeInfo_Location{Path: path, Span: []int32{0, 0, 1}, LeadingComments: proto.String(comment)}
}

// fixtureImage is a one-file proto image with comments: a service with a
// unary and a streaming method, messages with every field shape, an enum.
func fixtureImage() *descriptorpb.FileDescriptorSet {
	const pkg = "concord.fixture.v1"
	field := func(name string, number int32, kind descriptorpb.FieldDescriptorProto_Type, label descriptorpb.FieldDescriptorProto_Label, typeName string) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{
			Name: proto.String(name), Number: proto.Int32(number), Type: kind.Enum(), Label: label.Enum(),
			TypeName: typeNameOrNil(typeName), JsonName: proto.String(name),
		}
	}
	optional, repeated := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, descriptorpb.FieldDescriptorProto_LABEL_REPEATED
	file := &descriptorpb.FileDescriptorProto{
		Name: proto.String("concord/fixture/v1/greeter.proto"), Package: proto.String(pkg), Syntax: proto.String("proto3"),
		EnumType: []*descriptorpb.EnumDescriptorProto{{
			Name: proto.String("Mood"),
			Value: []*descriptorpb.EnumValueDescriptorProto{
				{Name: proto.String("MOOD_UNSPECIFIED"), Number: proto.Int32(0)},
				{Name: proto.String("MOOD_HAPPY"), Number: proto.Int32(1)},
			},
		}},
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: proto.String("HelloRequest"),
				Field: []*descriptorpb.FieldDescriptorProto{
					field("name", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, optional, ""),
					field("tags", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, repeated, ""),
				},
			},
			{
				Name: proto.String("HelloResponse"),
				Field: []*descriptorpb.FieldDescriptorProto{
					field("greeting", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, optional, ""),
					field("mood", 2, descriptorpb.FieldDescriptorProto_TYPE_ENUM, optional, "."+pkg+".Mood"),
					field("request", 3, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, optional, "."+pkg+".HelloRequest"),
					field("labels", 4, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, repeated, "."+pkg+".HelloResponse.LabelsEntry"),
				},
				NestedType: []*descriptorpb.DescriptorProto{{
					Name: proto.String("LabelsEntry"),
					Field: []*descriptorpb.FieldDescriptorProto{
						field("key", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, optional, ""),
						field("value", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, optional, ""),
					},
					Options: &descriptorpb.MessageOptions{MapEntry: proto.Bool(true)},
				}},
			},
			{Name: proto.String("Empty")},
		},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name: proto.String("GreeterService"),
			Method: []*descriptorpb.MethodDescriptorProto{
				{Name: proto.String("Hello"), InputType: proto.String("." + pkg + ".HelloRequest"), OutputType: proto.String("." + pkg + ".HelloResponse")},
				{Name: proto.String("Watch"), InputType: proto.String("." + pkg + ".Empty"), OutputType: proto.String("." + pkg + ".HelloResponse"), ServerStreaming: proto.Bool(true)},
				{Name: proto.String("Upload"), InputType: proto.String("." + pkg + ".HelloRequest"), OutputType: proto.String("." + pkg + ".Empty"), ClientStreaming: proto.Bool(true)},
				{Name: proto.String("Chat"), InputType: proto.String("." + pkg + ".HelloRequest"), OutputType: proto.String("." + pkg + ".HelloResponse"), ClientStreaming: proto.Bool(true), ServerStreaming: proto.Bool(true)},
			},
		}},
		SourceCodeInfo: &descriptorpb.SourceCodeInfo{Location: []*descriptorpb.SourceCodeInfo_Location{
			fixtureLocation([]int32{6, 0}, " GreeterService says hello.\n\n It is only a fixture.\n"),
			fixtureLocation([]int32{6, 0, 2, 0}, " Hello greets one person. <b>not markup</b>\n"),
			fixtureLocation([]int32{4, 0}, " HelloRequest names who to greet.\n"),
			fixtureLocation([]int32{4, 0, 2, 0}, " The person's name.\n"),
			fixtureLocation([]int32{5, 0}, " Mood of a greeting.\n"),
			fixtureLocation([]int32{5, 0, 2, 1}, " Cheerful.\n"),
		}},
	}
	return &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{file}}
}

func typeNameOrNil(name string) *string {
	if name == "" {
		return nil
	}
	return proto.String(name)
}

// fixtureTools are two tools in one area and one in another, with every
// schema feature the renderer handles.
func fixtureTools() []tools.Tool {
	object := func(properties string) json.RawMessage {
		return json.RawMessage(`{"type":"object","additionalProperties":false,` + properties + `}`)
	}
	return []tools.Tool{
		{
			Name: "things.list", Title: "List things", Description: "Lists things.\n\nNever <script>x</script>.",
			Scope: "thing:read", Risk: tools.RiskRead,
			InputSchema:  object(`"properties":{"limit":{"type":"integer","minimum":1,"maximum":50,"description":"Page size."}}`),
			OutputSchema: object(`"required":["things"],"properties":{"things":{"type":"array","items":{"$ref":"#/$defs/thing"}}},"$defs":{"thing":{"type":"object","properties":{"id":{"type":"string"}}}}`),
		},
		{
			Name: "things.send_one", Title: "Send one thing", Description: "Sends a thing.",
			Scope: "thing:send", Risk: tools.RiskSend,
			InputSchema:  object(`"required":["to"],"properties":{"to":{"type":"array","maxItems":10,"items":{"type":"string","format":"email"}},"nested":{"type":"object","properties":{"deep":{"type":"string"}}}}`),
			OutputSchema: object(`"properties":{"status":{"type":"string","enum":["queued"]}}`),
			Confirmation: func(json.RawMessage) string { return "sure?" },
		},
		{
			Name: "other.write", Title: "Write other", Description: "Writes.",
			Scope: "other:write", Risk: tools.RiskWrite,
			InputSchema:  object(`"properties":{}`),
			OutputSchema: object(`"properties":{}`),
		},
	}
}

func fixtureReasons() []reason.Info {
	return []reason.Info{
		{Reason: "NOT_FOUND", Code: connect.CodeNotFound, HTTPStatus: 404, SMTP: reason.SMTPReply{Code: 550, Enhanced: "5.1.3"}, Fix: "Check the id."},
		{Reason: "RATE_LIMITED", Code: connect.CodeResourceExhausted, HTTPStatus: 429, SMTP: reason.SMTPReply{Code: 451, Enhanced: "4.7.1"}, Retryable: true, Fix: "Wait for <b>Retry-After</b>."},
	}
}

const fixtureGuideMarkdown = "# Fixture guide\n\nSee [the other guide](./OTHER.md#second-part), [the code](../internal/x.go) and [outside](https://example.com/a?b=1&c=2).\n"

func fixtureSource(t *testing.T) Source {
	t.Helper()
	openAPI, err := os.ReadFile("testdata/openapi.json")
	require.NoError(t, err)
	return Source{
		OpenAPI:            openAPI,
		ProtoImage:         fixtureImage(),
		ProtoPackagePrefix: "concord.",
		Tools:              fixtureTools(),
		Reasons:            fixtureReasons(),
		Guides: []Guide{
			{Slug: "fixture", SourcePath: "docs/FIXTURE.md", Markdown: fixtureGuideMarkdown},
			{Slug: "other", SourcePath: "docs/OTHER.md", Markdown: "# Other\n\n## Second part\n\ntext\n"},
		},
		RepositoryURL: "https://github.com/example/repo",
		Version:       "1.2.3",
	}
}

// registryImage describes every Mail Core service from the generated Go
// descriptors. It is an inventory that does not use the code under test.
func registryImage(t *testing.T) *descriptorpb.FileDescriptorSet {
	t.Helper()
	image := &descriptorpb.FileDescriptorSet{}
	added := map[string]bool{}
	var add func(file protoreflect.FileDescriptor)
	add = func(file protoreflect.FileDescriptor) {
		if added[file.Path()] {
			return
		}
		added[file.Path()] = true
		for index := range file.Imports().Len() {
			add(file.Imports().Get(index).FileDescriptor)
		}
		image.File = append(image.File, protodesc.ToFileDescriptorProto(file))
	}
	protoregistry.GlobalFiles.RangeFiles(func(file protoreflect.FileDescriptor) bool {
		if file.Services().Len() > 0 && len(file.Package()) >= 8 && file.Package()[:8] == "concord." {
			add(file)
		}
		return true
	})
	require.NotEmpty(t, image.GetFile(), "no Mail Core descriptors are registered")
	return image
}

// writeRegistryImage writes registryImage as a buf image file.
func writeRegistryImage(t *testing.T) string {
	t.Helper()
	data, err := proto.Marshal(registryImage(t))
	require.NoError(t, err)
	imagePath := t.TempDir() + "/image.binpb"
	require.NoError(t, os.WriteFile(imagePath, data, 0o600))
	return imagePath
}
