package main

import (
	"fmt"
	"runtime"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/version"
	"github.com/spf13/cobra"
)

// Sourced from internal/version so main.Version stays a thin alias.
// -ldflags builds can still target either symbol; release scripts should prefer
// `-X github.com/KLIXPERT-io/dataforseo-cli/internal/version.Version=...`.

var versionShort bool

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print CLI version, Go version, platform, and pinned OpenAPI spec SHA",
	RunE: func(cmd *cobra.Command, args []string) error {
		w := cmd.OutOrStdout()
		if versionShort {
			fmt.Fprintln(w, version.Version)
			return nil
		}
		fmt.Fprintf(w, "dfseo:         %s\n", version.Version)
		fmt.Fprintf(w, "go:            %s\n", runtime.Version())
		fmt.Fprintf(w, "platform:      %s/%s\n", runtime.GOOS, runtime.GOARCH)
		fmt.Fprintf(w, "openapi_spec:  %s\n", version.OpenAPISpecSHA)
		return nil
	},
}

func init() {
	versionCmd.Flags().BoolVar(&versionShort, "short", false, "print only the CLI version string")
}
