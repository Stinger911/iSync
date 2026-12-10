// Command isyncd is the iSync background daemon (the systemd ExecStart
// target). It is equivalent to `isync daemon`.
package main

import (
	"os"

	"github.com/Stinger911/iSync/internal/cli"
)

func main() {
	os.Exit(cli.Daemon(cli.StdIO()))
}
