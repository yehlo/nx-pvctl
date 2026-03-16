package main

import (
	"github.com/yehlo/nx-pvctl/cmd"
)

// Set by -ldflags at build time.
var (
	Version   = "dev"
	Commit    = "unknown"
	BuildTime = "unknown"
)

func main() {
	cmd.SetBuildInfo(Version, Commit, BuildTime)
	cmd.Execute()
}
