// Command cc-team is the all-in-one process: gateway data plane, admin control
// plane and the background job scheduler in a single binary (lite mode).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"cc-team-go/internal/app"
	"cc-team-go/internal/platform"
	"cc-team-go/internal/version"
)

func main() {
	os.Args = normalizeArgs(os.Args)
	configPath := flag.String("config", "", "path to config file (empty = built-in defaults)")
	showVersion := flag.Bool("version", false, "print version and exit")
	diagPath := flag.String("diagnostics", "", "write a redacted diagnostics bundle to this path and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version.String())
		return
	}

	if *diagPath != "" {
		if err := writeDiagnostics(*configPath, *diagPath); err != nil {
			fatal(err)
		}
		return
	}

	a, err := app.Boot(*configPath, app.Options{WithAdmin: true, WithJobs: true})
	if err != nil {
		fatal(err)
	}
	defer a.Close()

	if err := platform.RunRole(a.Config.Current(), platform.RoleAll, a.Hooks()); err != nil {
		fatal(err)
	}
}

// writeDiagnostics boots the control plane without listeners or jobs and writes
// the same redacted bundle served by GET /api/diagnostics.
func writeDiagnostics(configPath, out string) error {
	a, err := app.Boot(configPath, app.Options{WithAdmin: true})
	if err != nil {
		return err
	}
	defer a.Close()
	if a.Admin == nil {
		return fmt.Errorf("admin server not initialised")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	bundle, err := a.Admin.BuildDiagnostics(ctx)
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, bundle, 0o600); err != nil {
		return err
	}
	fmt.Printf("diagnostics written to %s (%d bytes)\n", out, len(bundle))
	return nil
}

// normalizeArgs tolerates the common compose mistake of repeating the
// executable after the image ENTRYPOINT, e.g.
//
//	ENTRYPOINT ["/usr/local/bin/cc-team"]
//	command: ["/usr/local/bin/cc-team", "-config", "/etc/cc-team/config.yaml"]
//
// Without this, flag.Parse stops at the first positional argument and silently
// ignores -config, leaving the process without a persistent config path.
func normalizeArgs(args []string) []string {
	if len(args) > 1 && filepath.Base(args[0]) == filepath.Base(args[1]) {
		out := make([]string, 0, len(args)-1)
		out = append(out, args[0])
		out = append(out, args[2:]...)
		fmt.Fprintf(os.Stderr, "cc-team: ignoring duplicated executable argument %q (image ENTRYPOINT is already set; compose command should only contain flags)\n", args[1])
		return out
	}
	return args
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "cc-team: %v\n", err)
	os.Exit(1)
}
