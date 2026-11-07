// Command cc-etl migrates a legacy token-monitor SQLite database into a new
// CC Team database.
//
// Stop the legacy server before running it, take a WAL checkpoint backup, then:
//
//	cc-etl -source /backup/data.db -target-driver postgres \
//	  -target-dsn "postgres://cc:secret@127.0.0.1:5432/cc_team?sslmode=disable"
//
// The copy is idempotent: interrupting and re-running it is safe, and the
// second run reports "inserted 0" for every table. Use -dry-run to inspect the
// row counts without opening a target, and -verify afterwards to compare counts.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"

	"cc-team-go/internal/etl"
)

func main() {
	var (
		source      = flag.String("source", "", "path to the legacy SQLite data.db (required)")
		targetDrive = flag.String("target-driver", "postgres", "target driver: postgres | mysql | sqlite")
		targetDSN   = flag.String("target-dsn", "", "target DSN (sqlite: file path)")
		tables      = flag.String("tables", "", "comma-separated subset of tables (default: all)")
		batch       = flag.Int("batch", 1000, "rows per INSERT")
		dryRun      = flag.Bool("dry-run", false, "only count source rows, do not write")
		verify      = flag.Bool("verify", false, "compare source and target row counts")
		verbose     = flag.Bool("v", false, "debug logging")
	)
	flag.Parse()
	if *source == "" {
		fmt.Fprintln(os.Stderr, "-source is required")
		flag.Usage()
		os.Exit(2)
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	opts := etl.Options{
		SourcePath:   *source,
		TargetDriver: *targetDrive,
		TargetDSN:    *targetDSN,
		BatchSize:    *batch,
		DryRun:       *dryRun,
		Logger:       logger,
	}
	if strings.TrimSpace(*tables) != "" {
		for _, name := range strings.Split(*tables, ",") {
			if name = strings.TrimSpace(name); name != "" {
				opts.Tables = append(opts.Tables, name)
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *verify {
		counts, err := etl.Verify(ctx, opts)
		if err != nil {
			logger.Error("verify failed", "error", err)
			os.Exit(1)
		}
		printCounts(counts)
		return
	}

	report, err := etl.Run(ctx, opts)
	if report != nil {
		printReport(report)
	}
	if err != nil {
		logger.Error("etl failed", "error", err)
		os.Exit(1)
	}
	fmt.Printf("\nread %d rows, inserted %d rows\n", report.TotalRead, report.TotalWrite)
	if report.DryRun {
		fmt.Println("dry run: no target was written")
	}
}

func printReport(r *etl.Report) {
	tw := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TABLE\tREAD\tINSERTED\tSKIPPED\tNOTE")
	for _, tr := range r.Tables {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%s\n", tr.Table, tr.SourceRows, tr.Inserted, tr.Skipped, tr.Note)
	}
	_ = tw.Flush()
}

func printCounts(counts map[string][2]int64) {
	tw := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TABLE\tSOURCE\tTARGET\tOK")
	for table, c := range counts {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%v\n", table, c[0], c[1], c[0] == c[1])
	}
	_ = tw.Flush()
}
