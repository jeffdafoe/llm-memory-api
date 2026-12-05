// Command docgen writes docs/configuration.md from the config rows in
// migrations/seed.sql. Run it from go/server after changing a config row:
//
//	go run ./cmd/docgen
//
// The configdocs tests fail in CI while the committed page differs from what
// this writes. It is a developer tool; the release builds only cmd/memory-api.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/configdocs"
)

func main() {
	seedPath := flag.String("seed", "../../migrations/seed.sql", "path to seed.sql")
	outPath := flag.String("out", "../../docs/configuration.md", "path of the page to write")
	flag.Parse()

	if err := run(*seedPath, *outPath); err != nil {
		fmt.Fprintln(os.Stderr, "docgen:", err)
		os.Exit(1)
	}
}

func run(seedPath, outPath string) error {
	seed, err := os.ReadFile(seedPath)
	if err != nil {
		return err
	}
	rows, err := configdocs.ParseSeed(string(seed))
	if err != nil {
		return err
	}
	if err := os.WriteFile(outPath, configdocs.Render(rows), 0o644); err != nil {
		return err
	}
	fmt.Printf("wrote %s (%d config keys)\n", outPath, len(rows))
	return nil
}
