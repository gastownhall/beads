// Command preflight-go stands in for the go and gofmt executables that preflight
// runs. The name it is installed under, and its arguments, select the behavior.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func main() {
	dir, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}

	switch {
	case strings.TrimSuffix(filepath.Base(exe), ".exe") == "gofmt":
		record("PREFLIGHT_GOFMT_MARKER", map[string]any{"exe": exe, "args": os.Args[1:], "dir": dir})
		// Each installed copy reports the files listed beside it, if any.
		if listed, err := os.ReadFile(exe + ".unformatted"); err == nil {
			fmt.Print(string(listed))
		}
	case slices.Equal(os.Args[1:], []string{"env", "GOROOT"}):
		record("PREFLIGHT_GO_MARKER", map[string]any{
			"dir":         dir,
			"gotoolchain": os.Getenv("GOTOOLCHAIN"),
			"goproxy":     os.Getenv("GOPROXY"),
		})
		goroot := os.Getenv("PREFLIGHT_GOROOT")
		if goroot == "" {
			fmt.Fprintln(os.Stderr, "go: downloading the toolchain")
			fmt.Fprintln(os.Stderr, "go: synthetic toolchain not available")
			os.Exit(1)
		}
		fmt.Println(goroot)
	default:
		record("PREFLIGHT_LINT_MARKER", map[string]any{"args": os.Args[1:], "dir": dir})
		fmt.Println("synthetic checkout lint success")
	}
}

// record writes value as JSON to the file named by the environment variable.
func record(env string, value map[string]any) {
	marker, err := os.Create(os.Getenv(env))
	if err != nil {
		panic(err)
	}
	defer marker.Close()
	if err := json.NewEncoder(marker).Encode(value); err != nil {
		panic(err)
	}
}
