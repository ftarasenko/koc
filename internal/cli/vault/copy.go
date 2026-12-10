package vaultcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"sort"
	"strings"

	outcome "github.com/ftarasenko/koc/internal/migration"
	"github.com/ftarasenko/koc/internal/output"
	"github.com/ftarasenko/koc/internal/vault"
)

// copyFlags are the flags of "vault kv copy" that are independent of the source
// Vault's connection settings.
type copyFlags struct {
	recursive    bool
	dryRun       bool
	skipExisting bool
	verify       bool
	srcVersion   int
}

// copyOptions is the resolved input of the runKVCopy seam.
type copyOptions struct {
	copyFlags
	srcPath    string // resolved KV path within the source mount
	dstPath    string // resolved KV path within the destination mount
	srcDisplay string // the path as typed, for error messages
}

// copy statuses reported in the result table.
const (
	statusCopied  = "copied"
	statusSkipped = "skipped"
	statusWould   = "would copy"
	statusMissing = "missing"
	statusDeleted = "deleted on the source"
	statusDiffers = "differs"
)

// runKVCopy copies one secret, or a whole subtree with --recursive, from the
// source Vault to the destination. The plan is built first (walk, guard,
// skip-existing) so a --dry-run reports exactly the writes the real run would
// perform.
func runKVCopy(ctx context.Context, src, dst *vault.Client, o *output.Options, opts copyOptions, w io.Writer) error {
	if err := o.CheckColumns(kvCopyColumns...); err != nil {
		return err
	}
	srcMount, dstMount := src.KVMount(), dst.KVMount()
	if err := guardSelfCopy(src, dst, opts); err != nil {
		return err
	}

	rels, err := copyPlan(ctx, src, srcMount, opts)
	if err != nil {
		return err
	}
	if opts.verify && opts.skipExisting {
		return errors.New("--verify compares every secret; it cannot be combined with --skip-existing")
	}
	if opts.srcVersion > 0 && len(rels) > 1 {
		return fmt.Errorf("--src-version applies to a single secret, but %d were selected under %q", len(rels), opts.srcDisplay)
	}

	session := copySession{src: src, dst: dst, srcMount: srcMount, dstMount: dstMount, opts: opts}
	if opts.verify {
		return session.verify(ctx, o, rels, w)
	}
	rows := make([][]any, 0, len(rels))
	var skipped int
	for _, rel := range rels {
		row, wasSkipped, err := session.copyOne(ctx, rel)
		if err != nil {
			return err
		}
		if wasSkipped {
			skipped++
		}
		rows = append(rows, row)
	}

	// The summary goes to stderr so it never pollutes piped/structured output.
	fmt.Fprintf(os.Stderr, "%s: %d secret(s) %s, %d skipped\n",
		describeTarget(src, dst), len(rows)-skipped, copyVerb(opts.dryRun), skipped)

	return o.WriteList(w, output.Table{Columns: kvCopyColumns, Rows: rows})
}

// kvCopyColumns is what kv copy renders, checked against -c before the first
// write: once a secret has landed, an error reads as a failed copy.
var kvCopyColumns = []string{"Source", "Destination", "Keys", "Status"}

// copySession is the per-run state copying one secret needs: both clients, the
// KV mount each of them resolved, and the flags. It exists so copyOne is a
// method with one argument rather than a seven-parameter function.
type copySession struct {
	src, dst           *vault.Client
	srcMount, dstMount string
	opts               copyOptions
}

// copyOne copies the single secret at rel — a path relative to the source path,
// empty for a non-recursive copy — and returns its result-table row together
// with whether --skip-existing skipped it.
//
// Splitting it out of runKVCopy's loop leaves that loop with iteration and
// tallying, and puts every per-secret decision (the path guard, the
// skip-existing probe, --dry-run reading but not writing) behind one name.
func (s copySession) copyOne(ctx context.Context, rel string) ([]any, bool, error) {
	// rel comes from the SOURCE Vault's listing, and it is about to be joined
	// onto the destination path: a key like "../../../prod/openrc" would put the
	// WRITE outside the subtree the operator named, which guardSelfCopy cannot
	// catch because it only sees the paths before the join.
	if err := vault.ValidateRelPath(rel); err != nil {
		return nil, false, fmt.Errorf("source %q returned an unsafe secret path %q: %w", s.opts.srcDisplay, rel, err)
	}
	from, to := joinPath(s.opts.srcPath, rel), joinPath(s.opts.dstPath, rel)

	if s.opts.skipExisting {
		exists, err := s.dst.HasKV(ctx, s.dstMount, to)
		if err != nil {
			return nil, false, fmt.Errorf("checking destination %q: %w", to, err)
		}
		if exists {
			return []any{from, to, 0, statusSkipped}, true, nil
		}
	}

	// The source is read even for --dry-run: it makes the reported key count
	// real and proves read access before anybody trusts the preview.
	data, err := s.src.ReadKVDataAt(ctx, s.srcMount, from, s.opts.srcVersion)
	if sourceDeleted(rel, err) {
		return []any{from, to, 0, statusDeleted}, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("reading source %q: %w", from, err)
	}
	if s.opts.dryRun {
		return []any{from, to, len(data), statusWould}, false, nil
	}
	if err := s.dst.WriteKVData(ctx, s.dstMount, to, data); err != nil {
		return nil, false, fmt.Errorf("writing destination %q: %w", to, err)
	}
	return []any{from, to, len(data), statusCopied}, false, nil
}

// verify lists the secrets whose destination data is not the source's, by key
// name only, and fails when there is any.
func (s copySession) verify(ctx context.Context, o *output.Options, rels []string, w io.Writer) error {
	var rows [][]any
	for _, rel := range rels {
		if err := vault.ValidateRelPath(rel); err != nil {
			return fmt.Errorf("source %q returned an unsafe secret path %q: %w", s.opts.srcDisplay, rel, err)
		}
		from, to := joinPath(s.opts.srcPath, rel), joinPath(s.opts.dstPath, rel)
		want, err := s.src.ReadKVDataAt(ctx, s.srcMount, from, s.opts.srcVersion)
		deleted := sourceDeleted(rel, err)
		if err != nil && !deleted {
			return fmt.Errorf("reading source %q: %w", from, err)
		}
		have, err := s.dst.ReadKVDataAt(ctx, s.dstMount, to, 0)
		switch {
		case deleted && errors.Is(err, vault.ErrNotFound):
		case deleted && err == nil:
			rows = append(rows, []any{from, to, len(have), statusDeleted})
		case errors.Is(err, vault.ErrNotFound):
			rows = append(rows, []any{from, to, len(want), statusMissing})
		case err != nil:
			return fmt.Errorf("reading destination %q: %w", to, err)
		default:
			if keys := differingKeys(want, have); len(keys) > 0 {
				rows = append(rows, []any{from, to, len(want), statusDiffers + ": " + strings.Join(keys, ", ")})
			}
		}
	}
	fmt.Fprintf(os.Stderr, "%s: %d secret(s) checked, %d differ\n", describeTarget(s.src, s.dst), len(rels), len(rows))
	if len(rows) == 0 {
		return nil
	}
	if err := o.WriteList(w, output.Table{Columns: kvCopyColumns, Rows: rows}); err != nil {
		return err
	}
	return fmt.Errorf("%d secret(s) differ from the source: %w", len(rows), &outcome.PartialError{Count: len(rows)})
}

// sourceDeleted: a secret the listing returned but whose latest version is
// deleted or destroyed has no current data, so there is nothing to copy.
func sourceDeleted(rel string, err error) bool {
	return rel != "" && errors.Is(err, vault.ErrNotFound)
}

func differingKeys(want, have map[string]any) []string {
	var keys []string
	for k, v := range want {
		if hv, ok := have[k]; !ok || !reflect.DeepEqual(v, hv) {
			keys = append(keys, k)
		}
	}
	for k := range have {
		if _, ok := want[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// copyPlan returns the secret paths to copy, relative to the source path: a
// single empty element for a leaf secret, or every leaf of the subtree with -r.
func copyPlan(ctx context.Context, src *vault.Client, srcMount string, opts copyOptions) ([]string, error) {
	if !opts.recursive {
		// Reject a folder early: without this, reading it as a secret fails with a
		// bare 404 that gives no hint about -r.
		keys, err := src.ListKV(ctx, srcMount, opts.srcPath)
		if err != nil && !errors.Is(err, vault.ErrNotFound) {
			return nil, fmt.Errorf("inspecting source %q: %w", opts.srcPath, err)
		}
		if len(keys) > 0 {
			return nil, fmt.Errorf("%q is a folder, not a secret; pass -r to copy the subtree beneath it", opts.srcDisplay)
		}
		return []string{""}, nil
	}

	rels, err := src.WalkKV(ctx, srcMount, opts.srcPath)
	if err != nil {
		return nil, fmt.Errorf("listing source %q: %w", opts.srcPath, err)
	}
	if len(rels) == 0 {
		// -r on a leaf secret: copy it, the way "cp -r file dst" does.
		return []string{""}, nil
	}
	return rels, nil
}

// guardSelfCopy rejects the two ways a copy can eat its own tail: writing a
// secret onto itself, and mirroring a subtree into a path inside itself.
func guardSelfCopy(src, dst *vault.Client, opts copyOptions) error {
	sameVault := src.Addr() == dst.Addr() &&
		src.Namespace() == dst.Namespace() &&
		src.KVMount() == dst.KVMount()
	if !sameVault {
		return nil
	}
	if opts.srcPath == opts.dstPath {
		return fmt.Errorf("source and destination are the same secret (%s in %s)", opts.srcPath, src.KVMount())
	}
	if opts.recursive && strings.HasPrefix(opts.dstPath+"/", opts.srcPath+"/") {
		return fmt.Errorf("destination %q is inside the source subtree %q", opts.dstPath, opts.srcPath)
	}
	return nil
}

// joinPath appends a relative secret path to a base path.
func joinPath(base, rel string) string {
	if rel == "" {
		return base
	}
	return strings.Trim(base, "/") + "/" + rel
}

func copyVerb(dryRun bool) string {
	if dryRun {
		return "to copy"
	}
	return "copied"
}

// describeTarget renders the "where to where" line of the summary, naming the
// source Vault only when it differs from the destination.
func describeTarget(src, dst *vault.Client) string {
	if src.Addr() == dst.Addr() && src.Namespace() == dst.Namespace() {
		return dst.Addr()
	}
	return src.Addr() + " -> " + dst.Addr()
}
