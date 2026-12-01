package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/iam-mkd/WorldTree/internal/compose"
	"github.com/iam-mkd/WorldTree/internal/world"
	"github.com/spf13/cobra"
)

func newDoctorCmd() *cobra.Command {
	var prove, asJSON bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check that the running worlds are isolated from each other (--prove: also their data)",
		Long: `doctor checks every world of this registry that is ready and running:

  ports     each leased port is published only by the world's own containers (no other world,
            no other program), is leased to no other world, and accepts TCP connections
  volumes   no named volume or bind source is mounted by containers of two worlds, except
            mounts that compose analysis reported as shared (external volumes, system paths,
            read-only and file binds: see 'worldtree render')

With --prove it also writes a random token into each world's Postgres (a table named
worldtree_doctor_<token>) and Redis (key worldtree:doctor:<token>, expiring after 10 minutes),
asserts that no other world can see it, and removes it.

Exits 1 if any check fails. --json prints the report as JSON, for agents and CI.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if _, err := compose.CheckVersion(ctx); err != nil {
				return err
			}
			reg, err := openRegistry()
			if err != nil {
				return err
			}
			rep, err := world.NewDoctor(reg).Run(ctx, prove)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(rep); err != nil {
					return err
				}
			} else if err := printDoctor(out, rep); err != nil {
				return err
			}
			if n := len(rep.Failed()); n > 0 {
				return fmt.Errorf("%d check(s) failed: worlds are not isolated", n)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&prove, "prove", false, "also write a sentinel into each world's Postgres and Redis and check no other world sees it")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the report as JSON")
	return cmd
}

func printDoctor(out io.Writer, rep *world.DoctorReport) error {
	checked := 0
	for _, w := range rep.Worlds {
		if w.Skipped == "" {
			checked++
		} else {
			fmt.Fprintf(out, "skipped world %s (%s): %s\n", w.ID, w.Dir, w.Skipped)
		}
	}
	if len(rep.Checks) > 0 {
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "CHECK\tWORLD\tOTHER\tRESULT\tDETAIL")
		for _, c := range rep.Checks {
			other, res := c.Other, "ok"
			if other == "" {
				other = "-"
			}
			if !c.OK {
				res = "FAIL"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", c.Check, c.World, other, res, c.Detail)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	switch {
	case !rep.OK:
	case checked < 2:
		fmt.Fprintf(out, "%d running world(s): nothing to compare\n", checked)
	case rep.Proved:
		fmt.Fprintf(out, "isolation proved for %d world(s)\n", checked)
	case rep.ProveRequested:
		fmt.Fprintf(out, "%d world(s) isolated (ports, volumes); no two of them have a Postgres or Redis to compare, so data isolation is not proved\n", checked)
	default:
		fmt.Fprintf(out, "%d world(s) isolated (ports, volumes); add --prove to check Postgres and Redis data\n", checked)
	}
	return nil
}
