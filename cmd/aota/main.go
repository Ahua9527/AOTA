package main

import (
	"os"

	"github.com/Ahua9527/AOTA/internal/cli"
)

var (
	version = "dev"
	commit  = "none"
)

func main() {
	os.Exit(cli.Execute(version, commit))
}
