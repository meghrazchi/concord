package docsite

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
)

// repositoryGuides are the hand-written guides published with the site.
var repositoryGuides = []Guide{
	{Slug: "api", SourcePath: "docs/API.md"},
	{Slug: "integrations", SourcePath: "docs/INTEGRATIONS.md"},
	{Slug: "mcp-and-tools", SourcePath: "docs/MCP_AND_TOOLS.md"},
	{Slug: "smtp", SourcePath: "docs/SMTP.md"},
}

const (
	openAPIPath         = "internal/httpapi/openapi.json"
	versionFile         = "VERSION"
	protoPackagePrefix  = "concord."
	defaultRepositoryID = "https://github.com/meghrazchi/concord"
)

// Main is the entry point of cmd/docsite: it builds the site from the
// repository at -root and writes it to -out. It returns the exit code.
func Main(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("docsite", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", ".", "repository root")
	protoImage := flags.String("proto-image", "", "buf image of proto/ (go tool buf build -o <file>); required")
	outDir := flags.String("out", "", "output directory; required")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *protoImage == "" || *outDir == "" {
		fmt.Fprintln(stderr, "docsite: -proto-image and -out are required")
		return 2
	}
	files, err := buildFromRepository(*root, *protoImage)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := Write(*outDir, files); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stderr, "docsite: wrote %d files to %s\n", len(files), *outDir)
	return 0
}

// buildFromRepository gathers every source from the repository at root and
// builds the site.
func buildFromRepository(root, protoImagePath string) ([]File, error) {
	repository, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("docsite: opening the repository: %w", err)
	}
	defer repository.Close()
	openAPI, err := repository.ReadFile(openAPIPath)
	if err != nil {
		return nil, fmt.Errorf("docsite: reading the OpenAPI document: %w", err)
	}
	image, err := readProtoImage(protoImagePath)
	if err != nil {
		return nil, err
	}
	// The registry is built with no Mail Core: documenting a tool never
	// calls it.
	registry, err := tools.NewDefaultRegistry(tools.Core{})
	if err != nil {
		return nil, fmt.Errorf("docsite: building the tool registry: %w", err)
	}
	guides := make([]Guide, len(repositoryGuides))
	for index, guide := range repositoryGuides {
		markdown, readErr := repository.ReadFile(guide.SourcePath)
		if readErr != nil {
			return nil, fmt.Errorf("docsite: reading guide %s: %w", guide.SourcePath, readErr)
		}
		guide.Markdown = string(markdown)
		guides[index] = guide
	}
	version, err := repository.ReadFile(versionFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("docsite: reading %s: %w", versionFile, err)
	}
	return Build(Source{
		OpenAPI:            openAPI,
		ProtoImage:         image,
		ProtoPackagePrefix: protoPackagePrefix,
		Tools:              registry.Tools(),
		Reasons:            reason.All(),
		Guides:             guides,
		RepositoryURL:      defaultRepositoryID,
		Version:            strings.TrimSpace(string(version)),
	})
}

func readProtoImage(imagePath string) (*descriptorpb.FileDescriptorSet, error) {
	data, err := os.ReadFile(imagePath) //nolint:gosec // the image path is the caller's own command-line argument
	if err != nil {
		return nil, fmt.Errorf("docsite: reading the proto image: %w", err)
	}
	var image descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(data, &image); err != nil {
		return nil, fmt.Errorf("docsite: decoding the proto image: %w", err)
	}
	return &image, nil
}
