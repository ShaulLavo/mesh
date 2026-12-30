// installer-script prints the installer that Mesh sends to a host.
package main

import (
	"fmt"
	"os"

	installscript "github.com/shaul/mesh/scripts/install"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: installer-script GOOS")
		os.Exit(2)
	}
	script, ok := installscript.Script(os.Args[1])
	if !ok {
		fmt.Fprintf(os.Stderr, "Mesh has no installer for %q\n", os.Args[1])
		os.Exit(1)
	}
	if _, err := fmt.Print(script); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
