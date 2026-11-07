// Command worker runs the background scheduler (retention pruning and
// upstream-quota refresh) without serving data-plane or admin traffic.
package main

import (
	"flag"
	"fmt"
	"os"

	"cc-team-go/internal/app"
	"cc-team-go/internal/platform"
	"cc-team-go/internal/version"
)

func main() {
	configPath := flag.String("config", "", "path to config file (empty = built-in defaults)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version.String())
		return
	}

	a, err := app.Boot(*configPath, app.Options{WithJobs: true})
	if err != nil {
		fatal(err)
	}
	defer a.Close()

	if err := platform.RunRole(a.Config.Current(), platform.RoleWorker, a.Hooks()); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "worker: %v\n", err)
	os.Exit(1)
}
