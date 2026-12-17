package netboxcli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ftarasenko/koc/internal/auth"
	"github.com/ftarasenko/koc/internal/migration"
	"github.com/ftarasenko/koc/internal/netbox"
	"github.com/ftarasenko/koc/internal/output"
)

const migrateLong = `Move NetBox data from the source instance to the destination, with every
relation between the objects.

Objects are matched by natural keys (a site by its slug, an interface by its
device and name, an IP address by its VRF, address and assignment), so a run
against a destination that already holds part of the data plans only the rest.
An assigned IP can reuse a unique unassigned copy in the same VRF and tenant.
References are compared through the keys of what they point at, never by ID.

Not moved: users, groups, permissions and tokens; webhooks, event rules and
remote data sources (they point at the source's surroundings); per-user state
such as bookmarks and notifications; the change log and jobs.

Sources can run NetBox 4.3 or 4.6 and newer. Writes require NetBox 4.6 or
newer with ETag support. Dry-run and verification also accept 4.3 to 4.3.
Newer sources use the 4.6 model registry. Unknown endpoints stop the migration.

Objects are written in dependency order; references that close a cycle
(primary IPs, a virtual chassis master, references in custom fields) are set in
a second pass. Components a new device or module gets from its type's
templates are matched, not created twice. Nothing on the destination is
deleted. An object that cannot be matched or placed (no unique key, or a
reference to such an object) is reported and left out.

A run that fails part way is finished by running it again: every run matches
what the destination already holds. Created objects get the destination
token's user; journal entries get the current time.

--dry-run reads both sides and writes nothing. --verify checks a finished
move: it writes nothing, lists every object that is missing, differs or could
not be matched, and exits non-zero if there is one. --state saves the source
snapshot as one JSON file per endpoint.

Image attachments and device type images are files in the source's media
directory, which NetBox serves to a signed-in session but not to an API token
when it requires a login. --src-media-dir names a copy of that directory (or
the directory itself, on the source's host) to read them from.`

const migrateExample = `  export NETBOX_SRC_URL=https://netbox-old.example.com NETBOX_SRC_TOKEN=...
  export NETBOX_URL=https://netbox.example.com NETBOX_TOKEN=...
  koc netbox migrate --dry-run
  koc netbox migrate --dry-run --objects --state ./netbox-state
  koc netbox migrate --objects`

type migrateOptions struct {
	dryRun  bool
	verify  bool
	objects bool
	state   string
}

func newMigrateCommand(a *auth.Options, o *output.Options, src, dst *endpointFlags) *cobra.Command {
	var opts migrateOptions
	cmd := &cobra.Command{
		Use:     "migrate",
		Short:   "Move NetBox data with its relations to another instance",
		Long:    migrateLong,
		Example: migrateExample,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.Validate(); err != nil {
				return err
			}
			srcClient, err := src.client(a, "source")
			if err != nil {
				return err
			}
			dstClient, err := dst.client(a, "destination")
			if err != nil {
				return err
			}
			return runMigrate(cmd.Context(), srcClient, dstClient, o, opts, cmd.OutOrStdout())
		},
	}
	fl := cmd.Flags()
	fl.BoolVar(&opts.dryRun, "dry-run", false, "report what would change without writing to the destination")
	fl.BoolVar(&opts.verify, "verify", false, "write nothing; list every object that still differs from the source and fail if one does")
	fl.BoolVar(&opts.objects, "objects", false, "list every object to create or update, not one row per endpoint")
	fl.StringVar(&opts.state, "state", "", "directory to save the source snapshot in")
	fl.StringVar(&src.mediaDir, "src-media-dir", os.Getenv("NETBOX_SRC_MEDIA_DIR"),
		"a copy of the source's media directory, read for image attachments and device type images (env NETBOX_SRC_MEDIA_DIR)")
	return cmd
}

var (
	summaryColumns = []string{"Endpoint", "Source", "Create", "Update", "Up to date", "Unmatched", "Failed", "Destination only", "Note"}
	objectColumns  = []string{"Endpoint", "Object", "Action", "Detail"}
)

func runMigrate(ctx context.Context, src, dst *netbox.Client, o *output.Options, opts migrateOptions, w io.Writer) error {
	opts.dryRun = opts.dryRun || opts.verify
	cols := summaryColumns
	if opts.objects || opts.verify {
		cols = objectColumns
	}
	if err := o.CheckColumns(cols...); err != nil {
		return err
	}
	srcStatus, err := src.Status(ctx)
	if err != nil {
		return fmt.Errorf("source: %w", err)
	}
	dstStatus, err := dst.Status(ctx)
	if err != nil {
		return fmt.Errorf("destination: %w", err)
	}
	if err := netbox.CheckVersions(srcStatus.Version, dstStatus.Version); err != nil {
		return err
	}
	reg, err := netbox.NewRegistry(majorMinor(srcStatus.Version))
	if err != nil {
		return err
	}
	if err := checkEndpoints(ctx, src, reg); err != nil {
		return err
	}
	srcSnap, counts, err := netbox.Read(ctx, src, reg)
	if err != nil {
		return fmt.Errorf("source: %w", err)
	}
	if opts.state != "" {
		if err := saveSnapshot(opts.state, srcStatus.Version, srcSnap); err != nil {
			return err
		}
	}
	var plan *netbox.Plan
	if opts.dryRun {
		dstSnap, _, err := netbox.Read(ctx, dst, reg)
		if err != nil {
			return fmt.Errorf("destination: %w", err)
		}
		plan, err = netbox.BuildPlan(reg, srcStatus.Version, dstStatus.Version, srcSnap, dstSnap, counts)
		if err != nil {
			return err
		}
	} else {
		plan, err = netbox.Apply(ctx, reg, src, dst, srcStatus.Version, dstStatus.Version, srcSnap, counts)
		if err != nil {
			return err
		}
	}
	return render(plan, o, opts, w)
}

// render prints the plan or result and turns what is left undone into the exit status.
func render(plan *netbox.Plan, o *output.Options, opts migrateOptions, w io.Writer) error {
	var err error
	if opts.verify {
		return verified(plan, o, w)
	}
	if opts.objects {
		err = o.WriteList(w, output.Table{Columns: objectColumns, Rows: objectRows(plan)})
	} else {
		err = o.WriteList(w, output.Table{Columns: summaryColumns, Rows: summaryRows(plan)})
	}
	if err == nil && plan.Failed() > 0 {
		err = fmt.Errorf("%d object(s) could not be written; run the command again to retry", plan.Failed())
	}
	if err == nil && !opts.dryRun && plan.Unmatched() > 0 {
		err = &migration.PartialError{Count: plan.Unmatched()}
	}
	return err
}

func verified(plan *netbox.Plan, o *output.Options, w io.Writer) error {
	rows := objectRows(plan)
	fmt.Fprintf(os.Stderr, "%d object(s) checked, %d differ\n", len(plan.Changes), len(rows))
	if len(rows) == 0 {
		return nil
	}
	if err := o.WriteList(w, output.Table{Columns: objectColumns, Rows: rows}); err != nil {
		return err
	}
	return &migration.PartialError{Count: len(rows)}
}

func majorMinor(v string) string {
	parts := strings.SplitN(strings.SplitN(v, "-", 2)[0], ".", 3)
	if len(parts) < 2 {
		return v
	}
	return parts[0] + "." + parts[1]
}

// checkEndpoints refuses a source with endpoints the registry does not know:
// their data would be silently left behind.
func checkEndpoints(ctx context.Context, src *netbox.Client, reg *netbox.Registry) error {
	eps, err := src.Endpoints(ctx)
	if err != nil {
		return fmt.Errorf("source: %w", err)
	}
	var unknown []string
	for _, ep := range eps {
		if !reg.Known(ep) {
			unknown = append(unknown, ep)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("the source has API endpoints koc does not know how to move (a plugin?): %s",
			strings.Join(unknown, ", "))
	}
	return nil
}

func saveSnapshot(dir, version string, snap netbox.Snapshot) error {
	base := filepath.Join(dir, "snapshot")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(base)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("snapshot path must be a directory")
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	handle, err := root.Open(".")
	if err != nil {
		return err
	}
	opened, err := handle.Stat()
	if err == nil && !os.SameFile(info, opened) {
		err = fmt.Errorf("snapshot directory changed")
	}
	if err == nil {
		err = handle.Chmod(0o700)
	}
	_ = handle.Close()
	if err != nil {
		return err
	}
	meta := map[string]any{"netbox-version": version}
	files := map[string]any{"meta.json": meta}
	for ep, objs := range snap {
		if objs == nil {
			objs = []netbox.Object{}
		}
		files[strings.ReplaceAll(ep, "/", "__")+".json"] = objs
	}
	for name, v := range files {
		data, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		if err := writeSnapshotFile(root, name, data); err != nil {
			return fmt.Errorf("saving the snapshot: %w", err)
		}
	}
	return nil
}

func writeSnapshotFile(root *os.Root, name string, data []byte) error {
	temporary := ".snapshot-" + rand.Text()
	f, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(temporary) }()
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return root.Rename(temporary, name)
}

func summaryRows(p *netbox.Plan) [][]any {
	rows := make([][]any, 0, len(p.Summaries))
	for _, s := range p.Summaries {
		if s.Skip != "" {
			if s.Source > 0 {
				rows = append(rows, []any{s.Endpoint, s.Source, 0, 0, 0, 0, 0, 0, "not moved: " + s.Skip})
			}
			continue
		}
		if s.Source == 0 && s.DestinationOnly == 0 {
			continue
		}
		note := ""
		if s.FromTemplate > 0 && s.Failed == 0 {
			note = fmt.Sprintf("%d of the creates come with their parent from type templates", s.FromTemplate)
		}
		if len(s.NotMoved) > 0 && s.Source > 0 {
			if note != "" {
				note += "; "
			}
			note += "not moved: " + strings.Join(s.NotMoved, ", ")
		}
		rows = append(rows, []any{s.Endpoint, s.Source, s.Create, s.Update, s.Same, s.Unmatched, s.Failed, s.DestinationOnly, note})
	}
	return rows
}

func objectRows(p *netbox.Plan) [][]any {
	var rows [][]any
	for _, c := range p.Changes {
		if c.Action == netbox.ActionSame {
			continue
		}
		rows = append(rows, []any{c.Endpoint, c.Object, string(c.Action), c.Detail})
	}
	return rows
}
