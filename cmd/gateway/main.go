// Command gateway runs only the data plane: /v1/messages, /v1/responses, the
// profile-prefixed variants and local /v1/models. It is the role that scales
// horizontally behind a load balancer.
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

	a, err := app.Boot(*configPath, app.Options{})
	if err != nil {
		fatal(err)
	}
	defer a.Close()

	if err := platform.RunRole(a.Config.Current(), platform.RoleGateway, a.Hooks()); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "gateway: %v\n", err)
	os.Exit(1)
}
