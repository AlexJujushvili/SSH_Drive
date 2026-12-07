//go:build !windows

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "sshdrive-driver only runs on Windows (it mounts the server through WinFsp)")
	os.Exit(1)
}
