package cli

import (
	"errors"
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/iam-mkd/WorldTree/internal/compose"
	"github.com/iam-mkd/WorldTree/internal/registry"
	"github.com/iam-mkd/WorldTree/internal/world"
	"github.com/spf13/cobra"
)

func newGCCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "gc",
		Short: "Find orphaned worlds and remove them (dry run unless --yes)",
		Long: `gc joins the registry, the Docker resources labelled dev.worldtree.world and the
filesystem, and lists what is orphaned:

  - a world whose directory is gone (a deleted worktree)
  - a world whose first 'up' never finished (killed or failed), or whose 'down' did not finish
  - containers, volumes or networks of this registry that it has no record of
  - port leases of no world

A world that is busy (an 'up' or 'down' is running) is never touched, and neither is a world
whose dir still exists, that was ready once and whose later 'up' failed: it may hold data; 'up'
or 'down' it yourself. Resources of other registries (another WORLDTREE_HOME) are left alone,
also when the same dir was used with both, and also when that registry's dir does not exist
here: the Docker daemon may be shared with another machine or WSL distro.

Without --yes nothing is changed. With --yes each orphan is removed like 'worldtree down':
containers, networks, volumes (including its database), leases, registry record and
<dir>/.worldtree.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			reg, err := openRegistry()
			if err != nil {
				return err
			}
			d := world.NewDowner(reg, cmd.ErrOrStderr())
			scan, err := d.Orphans(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			for _, h := range scan.OtherHomes {
				dir := registry.OwnerDir(h)
				fmt.Fprintf(out, "skipping worlds of another registry: %s (run gc with WORLDTREE_HOME set to it", dir)
				if _, err := os.Stat(dir); os.IsNotExist(err) {
					fmt.Fprintf(out, "; not found on this machine. If it is really gone, remove its resources with"+
						" `docker rm/volume rm/network rm` filtered by label %s=%q", compose.LabelHome, h)
				}
				fmt.Fprintln(out, ")")
			}
			if n := len(scan.Shared); n > 0 {
				fmt.Fprintf(out, "skipping %d world id(s) with resources of more than one registry (same dir used with two WORLDTREE_HOMEs): %v\n", n, scan.Shared)
			}
			if n := len(scan.Unlabelled); n > 0 {
				fmt.Fprintf(out, "skipping %d world(s) whose resources name no registry (made before v0.1): %v\n", n, scan.Unlabelled)
			}
			if len(scan.Orphans) == 0 {
				fmt.Fprintln(out, "no orphans")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tREASON\tDIR")
			for _, o := range scan.Orphans {
				dir := o.Dir
				if dir == "" {
					dir = "-"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\n", o.ID, o.Reason, dir)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			if !yes {
				fmt.Fprintf(out, "\n%d orphan(s). Nothing removed; run `worldtree gc --yes` to remove them.\n", len(scan.Orphans))
				return nil
			}
			var failed []error
			removed := 0
			for _, o := range scan.Orphans {
				res, err := d.Collect(cmd.Context(), o)
				switch {
				case errors.Is(err, world.ErrBusy), errors.Is(err, world.ErrNotOrphan), errors.Is(err, world.ErrShared):
					fmt.Fprintf(out, "skipped %s: %v\n", o.ID, err)
				case err != nil:
					fmt.Fprintf(out, "failed  %s: %v\n", o.ID, err)
					failed = append(failed, err)
				default:
					removed++
					fmt.Fprintf(out, "removed %s", o.ID)
					if res.Swept > 0 {
						fmt.Fprintf(out, " (%d labelled resource(s) swept)", res.Swept)
					}
					fmt.Fprintln(out)
				}
			}
			fmt.Fprintf(out, "\nremoved %d of %d orphan(s)\n", removed, len(scan.Orphans))
			if len(failed) > 0 {
				return fmt.Errorf("gc failed for %d orphan(s); re-run `worldtree gc --yes`", len(failed))
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "remove the orphans (default: only list them)")
	return cmd
}
