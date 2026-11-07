// Command cc-team is the all-in-one process: gateway data plane, admin control
// plane and the background job scheduler in a single binary (lite mode).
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

	a, err := app.Boot(*configPath, app.Options{WithAdmin: true, WithJobs: true})
	if err != nil {
		fatal(err)
	}
	defer a.Close()

	if err := platform.RunRole(a.Config.Current(), platform.RoleAll, a.Hooks()); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "cc-team: %v\n", err)
	os.Exit(1)
}
