// Command stampreport prints the two version stamps, one per line.
// The buildinfo test builds it with -ldflags and runs it.
package main

import (
	"fmt"

	"github.com/quantumwake/statefs/pkg/buildinfo"
)

func main() {
	fmt.Println(buildinfo.Version)
	fmt.Println(buildinfo.Statefs())
}
