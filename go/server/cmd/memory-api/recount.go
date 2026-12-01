package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
)

// recountLockTimeout bounds each lock wait of the recount, per namespace. A
// namespace that a long write holds past it is reported, and a second run
// picks it up.
const recountLockTimeout = 5 * time.Second

// recountUsageCommand is `memory-api recount-usage`: it sets every
// namespace's usage counters to what its live notes add up to
// (notes.RecountUsage), prints each namespace it changed and each it could
// not check, and exits 1 if any could not be checked. It runs against the
// live database while the server runs, after a deploy that changed how the
// counters are charged; running it again changes nothing that is right.
func recountUsageCommand(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "Usage: memory-api recount-usage")
		return 1
	}
	ctx := context.Background()
	url, err := databaseURL()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Failed:", err.Error())
		return 1
	}
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Failed:", err.Error())
		return 1
	}
	defer pool.Close()
	return recountUsage(ctx, pool, os.Stdout, os.Stderr)
}

// recountUsage runs the recount on pool and writes its report: changes to
// out, failures to errOut. It returns the exit code.
func recountUsage(ctx context.Context, pool db.DB, out, errOut io.Writer) int {
	report, err := notes.RecountUsage(ctx, pool, recountLockTimeout)
	if err != nil {
		fmt.Fprintln(errOut, "Failed:", err.Error())
		return 1
	}
	for _, c := range report.Changed {
		created := ""
		if c.Created {
			created = " (row created)"
		}
		fmt.Fprintf(out, "%s: notes %d -> %d, bytes %d -> %d%s\n",
			c.Namespace, c.OldCount, c.NewCount, c.OldBytes, c.NewBytes, created)
	}
	for _, f := range report.Failed {
		fmt.Fprintf(errOut, "%s: not checked: %s\n", f.Namespace, f.Err.Error())
	}
	fmt.Fprintf(out, "Checked %d namespaces: %d changed, %d not checked.\n",
		report.Checked, len(report.Changed), len(report.Failed))
	if len(report.Failed) > 0 {
		return 1
	}
	return 0
}
