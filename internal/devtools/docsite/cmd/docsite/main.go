// Command docsite builds the static developer documentation site; see
// package docsite and docs/DEVELOPMENT.md.
package main

import (
	"os"

	"github.com/meghrazchi/concord/internal/devtools/docsite"
)

func main() { os.Exit(docsite.Main(os.Args[1:], os.Stderr)) }
