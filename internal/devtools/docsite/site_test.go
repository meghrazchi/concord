package docsite

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files in testdata/golden")

func filesByPath(files []File) map[string]string {
	byPath := make(map[string]string, len(files))
	for _, file := range files {
		byPath[file.Path] = string(file.Data)
	}
	return byPath
}

// TestGoldenFixtureSite pins the exact HTML of a small site that uses every
// renderer. Run `go test ./internal/devtools/docsite -update` after an
// intended change and review the diff.
func TestGoldenFixtureSite(t *testing.T) {
	t.Parallel()
	files, err := Build(fixtureSource(t))
	require.NoError(t, err)
	goldenDir := filepath.Join("testdata", "golden")
	if *updateGolden {
		require.NoError(t, os.RemoveAll(goldenDir))
	}
	for _, file := range files {
		if file.Path == stylesheetPath {
			continue
		}
		goldenPath := filepath.Join(goldenDir, filepath.FromSlash(file.Path))
		if *updateGolden {
			require.NoError(t, os.MkdirAll(filepath.Dir(goldenPath), 0o750))
			require.NoError(t, os.WriteFile(goldenPath, file.Data, 0o600))
			continue
		}
		want, readErr := os.ReadFile(goldenPath)
		require.NoError(t, readErr, "no golden file for %s; run the test with -update", file.Path)
		assert.Equal(t, string(want), string(file.Data), file.Path)
	}
	if !*updateGolden {
		var golden []string
		require.NoError(t, filepath.WalkDir(goldenDir, func(entry string, info os.DirEntry, walkErr error) error {
			if walkErr == nil && !info.IsDir() {
				rel, _ := filepath.Rel(goldenDir, entry)
				golden = append(golden, filepath.ToSlash(rel))
			}
			return walkErr
		}))
		var generated []string
		for _, file := range files {
			if file.Path != stylesheetPath {
				generated = append(generated, file.Path)
			}
		}
		assert.ElementsMatch(t, generated, golden, "a golden file has no page, or a page has no golden file")
	}
}

func TestBuildIsDeterministic(t *testing.T) {
	t.Parallel()
	first, err := Build(fixtureSource(t))
	require.NoError(t, err)
	second, err := Build(fixtureSource(t))
	require.NoError(t, err)
	assert.Equal(t, first, second)

	paths := make([]string, len(first))
	for index, file := range first {
		paths[index] = file.Path
	}
	assert.IsIncreasing(t, paths, "files are sorted by path")
}

func TestBuildRealSiteIsDeterministic(t *testing.T) {
	t.Parallel()
	imagePath := writeRegistryImage(t)
	first, err := buildFromRepository(repositoryRoot, imagePath)
	require.NoError(t, err)
	second, err := buildFromRepository(repositoryRoot, imagePath)
	require.NoError(t, err)
	require.Len(t, second, len(first))
	for index := range first {
		assert.Equal(t, first[index].Path, second[index].Path)
		assert.True(t, bytes.Equal(first[index].Data, second[index].Data), "%s differs between two runs", first[index].Path)
	}
}

// TestEverythingIsDocumented is the guard that a new endpoint, RPC, tool or
// reason cannot ship without appearing on the site: each is enumerated from
// its own source of truth, not from the generator.
func TestEverythingIsDocumented(t *testing.T) {
	t.Parallel()
	site := filesByPath(buildRealSite(t))
	allHTML := strings.Join(mapValues(site), "\n")

	t.Run("every REST operation", func(t *testing.T) {
		t.Parallel()
		raw, err := os.ReadFile(filepath.Join(repositoryRoot, "internal", "httpapi", "openapi.json"))
		require.NoError(t, err)
		var contract struct {
			Paths map[string]map[string]struct {
				OperationID string `json:"operationId"`
			} `json:"paths"`
		}
		require.NoError(t, json.Unmarshal(raw, &contract))
		count := 0
		for route, methods := range contract.Paths {
			for method, operation := range methods {
				if !isHTTPMethod(method) {
					continue
				}
				count++
				anchor := "op-" + operation.OperationID
				require.NotEmpty(t, operation.OperationID, "%s %s has no operationId", method, route)
				assert.Contains(t, allHTML, `id="`+anchor+`"`, "%s %s", method, route)
				assert.Contains(t, allHTML, "<code>"+escapeForTest(route)+"</code>", "%s %s", method, route)
			}
		}
		assert.Positive(t, count)
	})

	t.Run("every schema", func(t *testing.T) {
		t.Parallel()
		raw, err := os.ReadFile(filepath.Join(repositoryRoot, "internal", "httpapi", "openapi.json"))
		require.NoError(t, err)
		var contract struct {
			Components struct {
				Schemas map[string]json.RawMessage `json:"schemas"`
			} `json:"components"`
		}
		require.NoError(t, json.Unmarshal(raw, &contract))
		for name := range contract.Components.Schemas {
			assert.Contains(t, site[restSchemaPage], `id="schema-`+name+`"`, name)
		}
	})

	t.Run("every RPC and message", func(t *testing.T) {
		t.Parallel()
		count := 0
		protoregistry.GlobalFiles.RangeFiles(func(file protoreflect.FileDescriptor) bool {
			if !strings.HasPrefix(string(file.Package()), "concord.") {
				return true
			}
			for serviceIndex := range file.Services().Len() {
				service := file.Services().Get(serviceIndex)
				servicePage := site[rpcDir+slugify(strings.ReplaceAll(string(service.FullName()), ".", "-"))+".html"]
				require.NotEmpty(t, servicePage, "no page for %s", service.FullName())
				for methodIndex := range service.Methods().Len() {
					count++
					method := service.Methods().Get(methodIndex)
					assert.Contains(t, servicePage, `id="rpc-`+string(method.Name())+`"`, string(method.FullName()))
				}
			}
			for messageIndex := range file.Messages().Len() {
				message := file.Messages().Get(messageIndex)
				assert.Contains(t, site[rpcMessagePage], `id="`+string(message.FullName())+`"`, string(message.FullName()))
			}
			return true
		})
		assert.Positive(t, count)
	})

	t.Run("every registered tool", func(t *testing.T) {
		t.Parallel()
		registry, err := tools.NewDefaultRegistry(tools.Core{})
		require.NoError(t, err)
		for _, tool := range registry.Tools() {
			assert.Contains(t, allHTML, `id="tool-`+tool.Name+`"`, tool.Name)
			assert.Contains(t, site[toolsDir+"index.html"], "<code>"+tool.Name+"</code>", tool.Name)
		}
	})

	t.Run("every error reason", func(t *testing.T) {
		t.Parallel()
		for _, info := range reason.All() {
			assert.Contains(t, site[errorsPagePath], `id="reason-`+string(info.Reason)+`"`, string(info.Reason))
		}
	})

	t.Run("every guide", func(t *testing.T) {
		t.Parallel()
		for _, guide := range repositoryGuides {
			assert.Contains(t, site, guidePagePath(guide.Slug))
		}
	})
}

// TestReasonTableMatchesTheContract fails when the REST contract names a
// reason code the shared table lacks, or the other way round, so the Errors
// page and the OpenAPI Problem schema cannot disagree.
func TestReasonTableMatchesTheContract(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join(repositoryRoot, "internal", "httpapi", "openapi.json"))
	require.NoError(t, err)
	var contract struct {
		Components struct {
			Schemas struct {
				Problem struct {
					Properties struct {
						Reason struct {
							Known []string `json:"x-extensible-enum"`
						} `json:"reason"`
					} `json:"properties"`
				} `json:"Problem"`
			} `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(raw, &contract))
	table := make([]string, 0, len(reason.All()))
	for _, info := range reason.All() {
		table = append(table, string(info.Reason))
	}
	assert.ElementsMatch(t, table, contract.Components.Schemas.Problem.Properties.Reason.Known)
}

// TestInternalLinksResolve fails on a link to a page or an id that does not
// exist, anywhere on the real site.
func TestInternalLinksResolve(t *testing.T) {
	t.Parallel()
	site := filesByPath(buildRealSite(t))
	idsByPage := map[string]map[string]bool{}
	idPattern := regexp.MustCompile(`\sid="([^"]*)"`)
	for pagePath, content := range site {
		ids := map[string]bool{}
		for _, match := range idPattern.FindAllStringSubmatch(content, -1) {
			ids[match[1]] = true
		}
		idsByPage[pagePath] = ids
	}
	hrefPattern := regexp.MustCompile(`href="([^"]*)"`)
	checked := 0
	for pagePath, content := range site {
		for _, match := range hrefPattern.FindAllStringSubmatch(content, -1) {
			href := strings.ReplaceAll(match[1], "&amp;", "&")
			if strings.Contains(href, "://") || strings.HasPrefix(href, "mailto:") {
				continue
			}
			checked++
			target, fragment, _ := strings.Cut(href, "#")
			targetPage := pagePath
			if target != "" {
				targetPage = path.Join(path.Dir(pagePath), target)
			}
			require.Contains(t, site, targetPage, "%s links to %s, which is not generated", pagePath, href)
			if fragment != "" && strings.HasSuffix(targetPage, ".html") {
				assert.True(t, idsByPage[targetPage][fragment], "%s links to %s, but %s has no id %q", pagePath, href, targetPage, fragment)
			}
		}
	}
	assert.Greater(t, checked, 500)
}

// TestTextIsNeverMarkup puts markup and a script URL into every source of
// text and checks none reaches the site unescaped.
func TestTextIsNeverMarkup(t *testing.T) {
	t.Parallel()
	source := fixtureSource(t)
	source.Guides = append(source.Guides, Guide{
		Slug: "evil", SourcePath: "docs/EVIL.md",
		Markdown: "# <script>alert(1)</script>\n\n<img src=x onerror=alert(1)>\n\n[click](javascript:alert(1)) [data](data:text/html,x) `<b>`\n\n```html\n<script>x</script>\n```\n",
	})
	files, err := Build(source)
	require.NoError(t, err)
	for _, file := range files {
		if file.Path == stylesheetPath {
			continue
		}
		content := string(file.Data)
		assert.NotContains(t, content, "<script", file.Path)
		assert.NotContains(t, content, "<img", file.Path)
		assert.NotContains(t, content, "<b>", file.Path)
		assert.NotContains(t, content, "javascript:", file.Path)
		assert.NotContains(t, content, "data:text", file.Path)
		assert.NotContains(t, content, "onerror=alert(1)>", file.Path)
	}
}

func TestPagesAreAccessible(t *testing.T) {
	t.Parallel()
	files, err := Build(fixtureSource(t))
	require.NoError(t, err)
	for _, file := range files {
		if !strings.HasSuffix(file.Path, ".html") {
			continue
		}
		content := string(file.Data)
		assert.Contains(t, content, `<html lang="en">`, file.Path)
		assert.Contains(t, content, `<main id="content">`, file.Path)
		assert.Contains(t, content, `class="skip-link" href="#content"`, file.Path)
		assert.Equal(t, 1, strings.Count(content, "<h1"), "%s has exactly one h1", file.Path)
		assert.NotContains(t, content, "<script", file.Path, "the site needs no JavaScript")
		assert.NotContains(t, content, "http://", file.Path, "no external requests")
		if !strings.HasPrefix(file.Path, guidesDir) {
			assert.Equal(t, strings.Count(content, "<table"), strings.Count(content, "<caption>"), "%s: every table has a caption", file.Path)
		}
	}
}

func TestBuildErrors(t *testing.T) {
	t.Parallel()
	tests := map[string]func(*Source){
		"invalid OpenAPI JSON": func(s *Source) { s.OpenAPI = []byte("{") },
		"invalid tool schema":  func(s *Source) { s.Tools = []tools.Tool{{Name: "a.b", InputSchema: []byte("{")}} },
		"invalid output schema": func(s *Source) {
			s.Tools = []tools.Tool{{Name: "a.b", InputSchema: []byte("{}"), OutputSchema: []byte("[")}}
		},
		"guide slug not a slug":   func(s *Source) { s.Guides[0].Slug = "Not A Slug" },
		"guide without source":    func(s *Source) { s.Guides[0].SourcePath = "" },
		"unresolvable proto file": func(s *Source) { s.ProtoImage.File[0].Dependency = []string{"missing.proto"} },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			source := fixtureSource(t)
			mutate(&source)
			_, err := Build(source)
			require.Error(t, err)
		})
	}
}

func TestBuildWithoutOptionalSources(t *testing.T) {
	t.Parallel()
	files, err := Build(Source{})
	require.NoError(t, err)
	site := filesByPath(files)
	assert.Contains(t, site, "index.html")
	assert.Contains(t, site, stylesheetPath)
	assert.NotContains(t, site["index.html"], "REST API")
	assert.NotContains(t, site, "rest/index.html")
	assert.NotContains(t, site, errorsPagePath)
}

func TestWrite(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "site")
	require.NoError(t, Write(dir, []File{{Path: "a/b.html", Data: []byte("x")}}))
	written, err := os.ReadFile(filepath.Join(dir, "a", "b.html"))
	require.NoError(t, err)
	assert.Equal(t, "x", string(written))

	require.Error(t, Write("", nil))
	require.Error(t, Write(dir, []File{{Path: "../escape.html", Data: []byte("x")}}))
	require.Error(t, Write(filepath.Join(dir, "a", "b.html"), []File{{Path: "c.html"}}), "a file is not a directory")
}

func buildRealSite(t *testing.T) []File {
	t.Helper()
	files, err := buildFromRepository(repositoryRoot, writeRegistryImage(t))
	require.NoError(t, err)
	return files
}

func mapValues(m map[string]string) []string {
	values := make([]string, 0, len(m))
	for _, value := range m {
		values = append(values, value)
	}
	return values
}

func isHTTPMethod(key string) bool {
	for _, method := range httpMethods {
		if key == method {
			return true
		}
	}
	return false
}

// escapeForTest escapes the characters the generator escapes in a path.
func escapeForTest(route string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&#34;", "'", "&#39;").Replace(route)
}
