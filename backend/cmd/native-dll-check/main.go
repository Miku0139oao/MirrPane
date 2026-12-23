// Command native-dll-check verifies that native MirrPane DLLs (the OBS plugin
// and the DirectShow virtual camera) were built for the shared-memory protocol
// this source tree speaks. scripts/native-dlls.ps1 and package.ps1 run it so a
// mismatched or stale component fails the build with a clear message instead of
// shipping a DLL that silently never matches the section header.
//
// Usage: native-dll-check <dll> [<dll>...]
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: native-dll-check <dll> [<dll>...]")
		return 2
	}
	failed := false
	for _, path := range args {
		info, err := obsfeed.InspectDLL(path)
		if err != nil {
			fmt.Fprintf(stderr, "native-dll-check: %s: %v\n", path, err)
			failed = true
			continue
		}
		if info.Magic != obsfeed.Magic || info.Protocol != obsfeed.Version {
			fmt.Fprintf(stderr, "native-dll-check: %s: protocol v%d magic %#x, want protocol v%d magic %#x\n",
				path, info.Protocol, info.Magic, obsfeed.Version, obsfeed.Magic)
			failed = true
			continue
		}
		fmt.Fprintf(stdout, "%s: protocol v%d ok\n", path, info.Protocol)
	}
	if failed {
		return 1
	}
	return 0
}
