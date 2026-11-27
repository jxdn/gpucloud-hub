// Command hub is the NUS-IT GPU Cloud control plane.
//
// T01 skeleton: only --version works. Real behaviour arrives in later tasks (spec 09 §12).
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/jxdn/gpucloud-api/version"
)

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("hub", version.String())
		return
	}

	fmt.Fprintln(os.Stderr, "hub: not implemented yet (T01 skeleton). Try --version.")
	os.Exit(1)
}
