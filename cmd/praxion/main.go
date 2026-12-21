// Command praxion is the CLI entry point for the Praxion framework.
package main

import (
	"os"

	"praxion/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:]))
}
