// Package cli wires the worldtree commands.
package cli

import (
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/spf13/cobra"
)

// Set at build time via -ldflags "-X github.com/iam-mkd/WorldTree/internal/cli.version=...".
var (
	version = "dev"
	commit  = "none"
)

// NewRootCmd returns the root command with all subcommands attached.
func NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "worldtree",
		Short:         "Isolated local runtime worlds (compose, ports, Postgres, Redis) per git worktree",
		SilenceUsage:  true,
		SilenceErrors: false,
	}
	root.AddCommand(newVersionCmd(), newRenderCmd(), newUpCmd(), newDownCmd(), newPsCmd(), newEnvCmd(), newGCCmd(), newDoctorCmd(), newInitCmd())
	return root
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the worldtree version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			v, c := buildVersion(version, commit)
			fmt.Fprintf(cmd.OutOrStdout(), "worldtree %s (%s) %s/%s\n", v, c, runtime.GOOS, runtime.GOARCH)
		},
	}
}

// buildVersion falls back to the module version and VCS revision Go embeds itself, so a
// `go install ...@v0.1.0` binary (no ldflags) still reports v0.1.0.
func buildVersion(v, c string) (string, string) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return v, c
	}
	if v == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
		v = info.Main.Version
	}
	if c == "none" {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 7 {
				c = s.Value[:7]
			}
		}
	}
	return v, c
}
