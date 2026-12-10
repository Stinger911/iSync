// Command isync is the iSync CLI: login, folder-pair management, status,
// and one-off syncs. See README and internal/cli.
package main

import (
	"os"

	"github.com/Stinger911/iSync/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], cli.StdIO()))
}
