package vaultcli

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ftarasenko/koc/internal/auth"
	"github.com/ftarasenko/koc/internal/output"
	"github.com/ftarasenko/koc/internal/vault"
)

// "vault kv import" is the other half of "vault kv export": it reads the JUnit
// report, opens every payload and writes the secrets into the Vault the global
// --vault-* flags describe.
//
// Two report generations exist and both are accepted, so a deployment on an
// older release can be exported with what it already has and imported into a
// newer one:
//
//   - koc's own report: every <system-out> is a "koc-enc:v1" envelope, opened
//     with --identity.
//   - the report an older release's CI wrote with vault-helper.py --junit-save:
//     the same structure with the secret in cleartext. It is refused unless
//     --allow-plaintext says the operator knows what the file is.

// envelopePrefix tells a koc envelope from a cleartext payload.
const envelopePrefix = "koc-enc:"

// import statuses reported in the result table.
const (
	statusWritten      = "written"
	statusWouldWrite   = "would write"
	statusSkippedExist = "skipped (exists)"
	statusSkippedEmpty = "skipped (empty)"
)

var kvImportColumns = []string{"Source", "Destination", "Keys", "Status"}

// importFlags holds the flags of "vault kv import".
type importFlags struct {
	identity        string
	srcPrefix       string
	dstPrefix       string
	allowPlaintext  bool
	allowUnreadable bool
	dryRun          bool
	skipExisting    bool
}

// importSecret is one secret recovered from the report.
type importSecret struct {
	path string
	data map[string]any
	ssl  bool // rebuilt from per-key cases (an ssl_certificates secret)
}

// importReport is what a report holds once every payload has been opened.
type importReport struct {
	secrets    []*importSecret // sorted by path
	unreadable []string        // paths the export could not read at the source
	empty      []string        // paths that were empty at the source
}

// parseImportReport decodes the report and opens its payloads. priv may be nil
// when the report holds only cleartext (and plaintext is allowed).
func parseImportReport(r io.Reader, priv *rsa.PrivateKey, allowPlaintext bool) (*importReport, error) {
	var suite junitSuite
	if err := xml.NewDecoder(r).Decode(&suite); err != nil {
		return nil, fmt.Errorf("parsing the JUnit report: %w", err)
	}

	byPath := map[string]*importSecret{}
	rep := &importReport{}
	for _, tc := range suite.Cases {
		if err := rep.addCase(byPath, tc, priv, allowPlaintext); err != nil {
			return nil, err
		}
	}
	for _, s := range byPath {
		rep.secrets = append(rep.secrets, s)
	}
	sort.Slice(rep.secrets, func(i, j int) bool { return rep.secrets[i].path < rep.secrets[j].path })
	sort.Strings(rep.unreadable)
	sort.Strings(rep.empty)
	if len(rep.secrets) == 0 && len(rep.unreadable) == 0 && len(rep.empty) == 0 {
		return nil, errors.New("the report holds no secrets (is it a vault kv export?)")
	}
	return rep, nil
}

// addCase folds one test case into the report.
func (rep *importReport) addCase(byPath map[string]*importSecret, tc junitCase, priv *rsa.PrivateKey, allowPlaintext bool) error {
	if tc.Classname == classKVSSL {
		return rep.addSSLCase(byPath, tc, priv, allowPlaintext)
	}
	switch {
	case tc.Failure != nil:
		rep.unreadable = append(rep.unreadable, tc.Name)
		return nil
	case strings.TrimSpace(tc.SystemOut) == "":
		rep.empty = append(rep.empty, tc.Name)
		return nil
	}
	plaintext, err := openPayload(tc, priv, allowPlaintext)
	if err != nil {
		return err
	}
	var data map[string]any
	decoder := json.NewDecoder(bytes.NewReader(plaintext))
	decoder.UseNumber()
	if err := decoder.Decode(&data); err != nil {
		return fmt.Errorf("%s: the payload is not a JSON secret: %w", tc.Name, err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: payload has trailing JSON data", tc.Name)
	}
	if _, dup := byPath[tc.Name]; dup {
		return fmt.Errorf("%s: appears twice in the report", tc.Name)
	}
	byPath[tc.Name] = &importSecret{path: tc.Name, data: data}
	return nil
}

// addSSLCase adds one key of an ssl_certificates secret. The export writes one
// case per key, named "<path>:<key>", and a skipped case for an empty value.
func (rep *importReport) addSSLCase(byPath map[string]*importSecret, tc junitCase, priv *rsa.PrivateKey, allowPlaintext bool) error {
	path, key, ok := strings.Cut(tc.Name, ":")
	if !ok || path == "" || key == "" {
		return fmt.Errorf("%s: an ssl_certificates case must be named <path>:<key>", tc.Name)
	}
	if tc.Failure != nil {
		rep.unreadable = append(rep.unreadable, tc.Name)
		return nil
	}
	s := byPath[path]
	if s == nil {
		s = &importSecret{path: path, data: map[string]any{}, ssl: true}
		byPath[path] = s
	}
	if !s.ssl {
		return fmt.Errorf("%s: the path is both a whole secret and an ssl_certificates secret", path)
	}
	if _, dup := s.data[key]; dup {
		return fmt.Errorf("%s: appears twice in the report", tc.Name)
	}
	if strings.TrimSpace(tc.SystemOut) == "" {
		s.data[key] = "" // the export skips an empty value; restore it as one
		return nil
	}
	plaintext, err := openPayload(tc, priv, allowPlaintext)
	if err != nil {
		return err
	}
	s.data[key] = string(plaintext)
	return nil
}

// openPayload returns the payload of one case: decrypted when it is a koc
// envelope, verbatim when it is cleartext and the operator allowed that.
func openPayload(tc junitCase, priv *rsa.PrivateKey, allowPlaintext bool) ([]byte, error) {
	if strings.HasPrefix(strings.TrimSpace(tc.SystemOut), envelopePrefix) {
		if priv == nil {
			return nil, fmt.Errorf("%s: the payload is encrypted; pass --identity with the private key", tc.Name)
		}
		// The case name is the additional authenticated data: a payload moved to
		// another case fails here instead of landing under a wrong path.
		plaintext, err := decryptPayload(priv, tc.Name, tc.SystemOut)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", tc.Name, err)
		}
		return plaintext, nil
	}
	if !allowPlaintext {
		return nil, fmt.Errorf("%s: the payload is cleartext (an older release's vault-helper.py report); "+
			"re-run with --allow-plaintext if you trust this file, and delete it afterwards", tc.Name)
	}
	return []byte(tc.SystemOut), nil
}

// importTarget maps an exported secret path onto the destination: --src-prefix
// is removed (the path must have it) and --dst-prefix is put in its place.
func importTarget(path, srcPrefix, dstPrefix string) (string, error) {
	if err := vault.ValidateRelPath(path); err != nil || path == "" {
		return "", fmt.Errorf("the report names an unsafe secret path %q", path)
	}
	rest := path
	if srcPrefix = strings.Trim(srcPrefix, "/"); srcPrefix != "" {
		switch {
		case path == srcPrefix:
			rest = ""
		case strings.HasPrefix(path, srcPrefix+"/"):
			rest = strings.TrimPrefix(path, srcPrefix+"/")
		default:
			return "", fmt.Errorf("%q is not under --src-prefix %q", path, srcPrefix)
		}
	}
	dst := strings.Trim(dstPrefix, "/")
	if rest != "" {
		dst = strings.Trim(dst+"/"+rest, "/")
	}
	if dst == "" {
		return "", fmt.Errorf("%q maps to an empty destination path", path)
	}
	return dst, nil
}

// runKVImport writes the report's secrets. The plan (open every payload, map
// every path, probe --skip-existing) is built before the first write, so a
// report that cannot be opened, or one path outside --src-prefix, fails with
// nothing written, and --dry-run shows exactly what the real run does.
func runKVImport(ctx context.Context, dst *vault.Client, rep *importReport, o *output.Options, f importFlags, w io.Writer) error {
	if err := o.CheckColumns(kvImportColumns...); err != nil {
		return err
	}
	if len(rep.unreadable) > 0 && !f.allowUnreadable {
		return fmt.Errorf("the export could not read %d secret(s) at the source, so the import would be incomplete: %s "+
			"(fix the export, or pass --allow-unreadable)", len(rep.unreadable), strings.Join(rep.unreadable, ", "))
	}

	mount := dst.KVMount()
	type step struct {
		secret *importSecret
		to     string
		skip   bool
	}
	steps := make([]step, 0, len(rep.secrets))
	seen := map[string]string{}
	for _, s := range rep.secrets {
		to, err := importTarget(s.path, f.srcPrefix, f.dstPrefix)
		if err != nil {
			return err
		}
		if from, dup := seen[to]; dup {
			return fmt.Errorf("%q and %q both map to %q", from, s.path, to)
		}
		seen[to] = s.path
		st := step{secret: s, to: to}
		if f.skipExisting {
			exists, err := dst.HasKV(ctx, mount, to)
			if err != nil {
				return fmt.Errorf("checking destination %q: %w", to, err)
			}
			st.skip = exists
		}
		steps = append(steps, st)
	}

	rows := make([][]any, 0, len(steps)+len(rep.empty))
	var written, skipped int
	for _, st := range steps {
		status := statusWritten
		switch {
		case st.skip:
			status = statusSkippedExist
			skipped++
		case f.dryRun:
			status = statusWouldWrite
			written++
		default:
			if err := dst.WriteKVData(ctx, mount, st.to, st.secret.data); err != nil {
				return fmt.Errorf("writing destination %q: %w", st.to, err)
			}
			written++
		}
		rows = append(rows, []any{st.secret.path, st.to, len(st.secret.data), status})
	}
	for _, p := range rep.empty {
		to, err := importTarget(p, f.srcPrefix, f.dstPrefix)
		if err != nil {
			return err
		}
		rows = append(rows, []any{p, to, 0, statusSkippedEmpty})
		skipped++
	}

	verb := "written"
	if f.dryRun {
		verb = "to write"
	}
	fmt.Fprintf(os.Stderr, "%s: %d secret(s) %s, %d skipped, %d unreadable at the source\n",
		dst.Addr(), written, verb, skipped, len(rep.unreadable))
	return o.WriteList(w, output.Table{Columns: kvImportColumns, Rows: rows})
}

const kvImportLong = `Write the secrets of an export report into a Vault.

This is the other half of "vault kv export": it opens every payload of the JUnit
report and writes the secrets into the Vault the --vault-* flags describe, so a
deployment exported from one release can be restored into another (for example a
ks2025.1 export into a ks2026.2.x Vault). Paths are mount-relative, as in the
report.

Two reports are accepted:

  - koc's own (encrypted) report: pass --identity with the private key matching
    the --recipient the export used.
  - the cleartext report an older release's CI wrote with vault-helper.py
    --junit-save: it holds every secret readable, so it is refused unless
    --allow-plaintext is given. Delete such a file after the import.

Every payload is opened and every path mapped before the first write, so a bad
report, a wrong key or a path outside --src-prefix fails with nothing written.
Use --dry-run to see the plan, and --skip-existing to keep what the destination
already holds (by default an existing secret is overwritten, as a new KV version).

--src-prefix and --dst-prefix remap paths: the source prefix is removed and the
destination prefix put in its place, for a deployment that is renamed in the
new Vault.

An export marks a secret it could not read at the source as a failure. The import
refuses such a report (it would be incomplete) unless --allow-unreadable is
given. Empty secrets are skipped. Only the latest version of a secret is carried:
KV version history and custom metadata are not part of an export.

Pass "-" to read the report from stdin.`

const kvImportExample = `  # restore a koc export into the Vault the environment points at
  koc vault kv import vault.xml --identity koc-export.key

  # preview an older release's cleartext report, remapping the deployment name
  koc vault kv import --dry-run --allow-plaintext \
    --src-prefix deployments/example/old --dst-prefix deployments/example/new \
    ks2025.1-vault.xml`

func newKVImportCommand(a *auth.Options, o *output.Options) *cobra.Command {
	f := &importFlags{}
	cmd := &cobra.Command{
		Use:     "import <report.xml>",
		Short:   "Write the secrets of an export report into a Vault",
		Long:    kvImportLong,
		Example: kvImportExample,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.Validate(); err != nil {
				return err
			}
			var priv *rsa.PrivateKey
			if f.identity != "" {
				var err error
				if priv, err = loadIdentity(f.identity); err != nil {
					return err
				}
			}
			r := cmd.InOrStdin()
			if args[0] != "-" {
				file, err := os.Open(args[0])
				if err != nil {
					return fmt.Errorf("opening %q: %w", args[0], err)
				}
				defer func() { _ = file.Close() }()
				r = file
			}
			rep, err := parseImportReport(r, priv, f.allowPlaintext)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			client, err := newVaultClient(ctx, a)
			if err != nil {
				return err
			}
			mount := client.KVMount()
			f.srcPrefix = vault.ResolvePath("", mount, "/"+strings.Trim(f.srcPrefix, "/"))
			f.dstPrefix = vault.ResolvePath("", mount, "/"+strings.Trim(f.dstPrefix, "/"))
			return runKVImport(ctx, client, rep, o, *f, cmd.OutOrStdout())
		},
	}
	fl := cmd.Flags()
	fl.StringVarP(&f.identity, "identity", "i", os.Getenv("KOC_EXPORT_IDENTITY"),
		"PEM file with the RSA private key for an encrypted report (env KOC_EXPORT_IDENTITY)")
	fl.StringVar(&f.srcPrefix, "src-prefix", "", "remove this prefix from every path in the report (default: none)")
	fl.StringVar(&f.dstPrefix, "dst-prefix", "", "put this prefix in front of every path (default: none)")
	fl.BoolVar(&f.allowPlaintext, "allow-plaintext", false, "accept a cleartext report (an older release's vault-helper.py export)")
	fl.BoolVar(&f.allowUnreadable, "allow-unreadable", false, "import although the export could not read some secrets at the source")
	fl.BoolVar(&f.dryRun, "dry-run", false, "show what would be written, write nothing")
	fl.BoolVar(&f.skipExisting, "skip-existing", false, "keep a secret the destination already has instead of overwriting it")
	return cmd
}
