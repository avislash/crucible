// Command crucible is the crucible CLI, local service and hub processes in one binary.
package main

import (
	"os"

	"github.com/avislash/crucible/internal/cli"
)

func main() {
	os.Exit(cli.Execute(os.Args[1:], os.Stdout, os.Stderr))
}
