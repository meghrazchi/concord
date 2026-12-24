// Package consoleserver serves a web console's static export (ADR-007
// addendum "serving the static exports in the cluster").
//
// One implementation backs both console binaries, cmd/console (the
// organization console and webmail) and cmd/staff-console (the staff
// console). Each image carries one export in its ko data directory
// (KO_DATA_PATH):
//
//	site/          the export's out/ directory
//	headers.json   the export's csp/headers.json
//
// The whole export is read into memory at start, so a request never touches
// the file system: a path is served only when it names a file the export
// contains, which rules out traversal, directory listings and dotfiles by
// construction. The binary refuses to start on an incomplete export, so a
// build that forgot the web step fails loudly instead of serving 404s.
package consoleserver
