// Command crew-system lets a script outside any session (a systemd timer, a
// cron job) send crew mail and write on crew-board as its own producer,
// system/NAME.
//
//	crew-system --name NAME send [--policy P] [--op ID] --to ADDRESS TEXT...|-
//	crew-system --name NAME board new|reply|boards|threads|search ARGS...
package main

import (
	"context"
	"os"

	"crew-services/internal/crewcli"
)

func main() {
	os.Exit(crewcli.SystemMain(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
