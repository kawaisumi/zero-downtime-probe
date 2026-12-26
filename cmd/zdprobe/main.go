// Command zdprobe checks that a deployment causes no downtime.
package main

import (
	"os"

	"github.com/kawaisumi/zero-downtime-probe/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr))
}
