// Package docsite builds the public developer documentation as a static
// site: plain HTML and CSS, no JavaScript, no external requests.
//
// Every page is generated from a source of truth that already exists, so a
// new endpoint, RPC or tool cannot be missing from the site:
//
//   - the REST contract (internal/httpapi/openapi.json),
//   - the ConnectRPC contracts (a buf image of proto/, with comments),
//   - the tool registry (internal/tools), and
//   - the error reason table (internal/platform/reason).
//
// The hand-written guides in docs/ are rendered from Markdown by a small
// renderer that escapes everything: descriptions and guides are text, never
// HTML. Output is deterministic (sorted, no timestamps) so it can be golden
// tested and diffed.
package docsite
