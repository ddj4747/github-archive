// github-archive-review-credentials reclassifies an existing credential database.
// Historical rows and scanned-commit markers are preserved.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"githubarchive/internal/store"
)

func main() {
	database := flag.String("database", "", "existing credentials.sqlite or legacy archive SQLite filename")
	dryRun := flag.Bool("dry-run", false, "show classification counts without modifying the database")
	flag.Parse()
	if *database == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "-database must name an existing credential database or legacy archive SQLite file")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stats, err := store.ReviewCredentialFile(ctx, *database, *dryRun)
	if err != nil {
		// Never include raw findings or database error details in diagnostics.
		fmt.Fprintln(os.Stderr, "credential review failed; database must contain findings and be writable unless -dry-run is set")
		os.Exit(1)
	}
	fmt.Printf("Findings: %d; retained: %d; filtered: %d. Historical rows and scanned commits are unchanged.\n",
		stats.Total, stats.Accepted, stats.Suppressed)
}
