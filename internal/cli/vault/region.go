package vaultcli

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"

	"github.com/spf13/cobra"

	"github.com/ftarasenko/koc/internal/auth"
	outcome "github.com/ftarasenko/koc/internal/migration"
	"github.com/ftarasenko/koc/internal/output"
	"github.com/ftarasenko/koc/internal/vault"
)

func newRegionCommand(a *auth.Options, o *output.Options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "region",
		Short: "Work with a KeyStack region's secrets",
	}
	cmd.AddCommand(newRegionAdoptCommand(a, o))
	return cmd
}

const regionAdoptLong = `Fit a region's secrets, copied from another LCM, to the LCM this Vault serves.

Run it after "vault kv copy" has brought the region's subtree over and before the
region's first pipeline on the new LCM. It changes two secrets under REGION:

  passwords_yml     the passwords the region's admin UI and Docker use to log in
                    to this LCM's GitLab and Nexus are set from --accounts. The
                    setup job never re-reads these once passwords_yml exists.
  ssl_certificates  the certificates this LCM's PKI issues (haproxy_pem,
                    haproxy_internal_pem, backend_pem with backend_key_pem) are
                    removed when another CA issued them. The setup job reissues
                    a missing one but keeps a foreign one, which the region's
                    services then fail to trust.

A key that passwords_yml does not have is left alone. Each changed secret gets
one new KV version; values are never printed.

--verify writes nothing, lists what is still to change and exits non-zero if
anything is.`

const regionAdoptExample = `  # Preview, then apply, on the LCM the region moves to
  koc vault region adopt --dry-run region1
  koc vault region adopt region1

  # A PKI engine mounted somewhere else
  koc vault region adopt --pki-mount pki_int region1`

// adoptOptions is the resolved input of the runRegionAdopt seam.
type adoptOptions struct {
	regionPath   string
	accountsPath string
	pkiMount     string
	dryRun       bool
	verify       bool
}

func newRegionAdoptCommand(a *auth.Options, o *output.Options) *cobra.Command {
	var opts adoptOptions
	var accounts string
	cmd := &cobra.Command{
		Use:     "adopt <region>",
		Short:   "Point a copied region's secrets at this LCM's accounts and PKI",
		Long:    regionAdoptLong,
		Example: regionAdoptExample,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.Validate(); err != nil {
				return err
			}
			ctx := cmd.Context()
			client, err := newVaultClient(ctx, a)
			if err != nil {
				return err
			}
			opts.regionPath = vault.ResolvePath(a.VaultKVPrefix, client.KVMount(), args[0])
			opts.accountsPath = vault.ResolvePath(a.VaultKVPrefix, client.KVMount(), accounts)
			return runRegionAdopt(ctx, client, o, opts, cmd.OutOrStdout())
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&accounts, "accounts", "secrets/accounts", "the LCM's service-account secret")
	fl.StringVar(&opts.pkiMount, "pki-mount", "installer", "the PKI secrets engine that issues the region's certificates")
	fl.BoolVar(&opts.dryRun, "dry-run", false, "report what would change without writing")
	fl.BoolVar(&opts.verify, "verify", false, "write nothing; list what is still to change and fail if anything is")
	return cmd
}

// adoptPasswords maps passwords_yml keys to the accounts keys they must equal.
// The setup job refreshes the region's other account tokens itself.
var adoptPasswords = []struct{ key, source string }{
	{"adminui_gitlab_password", "gitlab_ks_admin_password"},
	{"adminui_gitlab_scheduler_bot_password", "gitlab_scheduler_bot_password"},
	{"adminui_nexus_password", "nexus_admin_password"},
	{"docker_registry_password", "nexus_admin_password"},
}

// adoptCerts are the ssl_certificates entries the LCM's PKI issues, each with
// the keys that go away together with it.
var adoptCerts = []struct {
	cert string
	with []string
}{
	{"haproxy_pem", nil},
	{"haproxy_internal_pem", nil},
	{"backend_pem", []string{"backend_key_pem"}},
}

const (
	adoptUpdate = "update"
	adoptRemove = "remove"
	adoptSkip   = "skip"
)

var regionAdoptColumns = []string{"Secret", "Key", "Action", "Reason"}

type adoptChange struct {
	secret, key, action, reason string
}

// adoptPlan is one secret's planned new data and the changes that lead to it.
type adoptPlan struct {
	path    string
	version int
	data    map[string]any
	changes []adoptChange
}

func (p adoptPlan) dirty() bool {
	for _, c := range p.changes {
		if c.action != adoptSkip {
			return true
		}
	}
	return false
}

func runRegionAdopt(ctx context.Context, client *vault.Client, o *output.Options, opts adoptOptions, w io.Writer) error {
	if err := o.CheckColumns(regionAdoptColumns...); err != nil {
		return err
	}
	if opts.dryRun && opts.verify {
		return errors.New("--dry-run and --verify both write nothing; pass one of them")
	}
	mount := client.KVMount()
	passwords, err := planPasswords(ctx, client, mount, opts)
	if err != nil {
		return err
	}
	certs, err := planCerts(ctx, client, mount, opts)
	if err != nil {
		return err
	}

	var rows [][]any
	unresolved := 0
	for _, p := range []adoptPlan{passwords, certs} {
		if p.dirty() && !opts.dryRun && !opts.verify {
			if err := client.WriteKVDataCAS(ctx, mount, p.path, p.data, p.version); err != nil {
				return fmt.Errorf("writing %q: %w", p.path, err)
			}
		}
		for _, c := range p.changes {
			if c.action == adoptSkip {
				unresolved++
			}
			rows = append(rows, []any{c.secret, c.key, adoptLabel(c.action, opts), c.reason})
		}
	}

	fmt.Fprintf(os.Stderr, "%s: %s: %d change(s) %s\n", client.Addr(), opts.regionPath, len(rows), adoptVerb(opts))
	if opts.verify && len(rows) == 0 {
		return nil
	}
	if err := o.WriteList(w, output.Table{Columns: regionAdoptColumns, Rows: rows}); err != nil {
		return err
	}
	if opts.verify || (unresolved > 0 && !opts.dryRun) {
		remaining := unresolved
		if opts.verify {
			remaining = len(rows)
		}
		return fmt.Errorf("%d change(s) still to make in %s: %w", remaining, opts.regionPath, &outcome.PartialError{Count: remaining})
	}
	return nil
}

func planPasswords(ctx context.Context, client *vault.Client, mount string, opts adoptOptions) (adoptPlan, error) {
	accounts, err := client.ReadKVDataAt(ctx, mount, opts.accountsPath, 0)
	if err != nil {
		return adoptPlan{}, fmt.Errorf("reading %q: %w", opts.accountsPath, err)
	}
	p := adoptPlan{path: joinPath(opts.regionPath, "passwords_yml")}
	secret, err := client.ReadKVSecretAt(ctx, mount, p.path, 0)
	if err != nil {
		return adoptPlan{}, fmt.Errorf("reading %q: %w", p.path, err)
	}
	p.data, p.version = secret.Data, secret.Metadata.Version
	for _, m := range adoptPasswords {
		have, ok := p.data[m.key]
		if !ok {
			continue
		}
		want, _ := accounts[m.source].(string)
		switch {
		case want == "":
			p.changes = append(p.changes, adoptChange{p.path, m.key, adoptSkip, opts.accountsPath + " has no " + m.source})
		case !reflect.DeepEqual(have, want):
			p.data[m.key] = want
			p.changes = append(p.changes, adoptChange{p.path, m.key, adoptUpdate, "differs from " + m.source})
		}
	}
	return p, nil
}

func planCerts(ctx context.Context, client *vault.Client, mount string, opts adoptOptions) (adoptPlan, error) {
	caPEM, err := client.PKICACert(ctx, opts.pkiMount)
	if err != nil {
		return adoptPlan{}, fmt.Errorf("reading the CA of PKI mount %q: %w", opts.pkiMount, err)
	}
	ca, err := firstCert(caPEM)
	if err != nil {
		return adoptPlan{}, fmt.Errorf("PKI mount %q: %w", opts.pkiMount, err)
	}
	p := adoptPlan{path: joinPath(opts.regionPath, "ssl_certificates")}
	secret, err := client.ReadKVSecretAt(ctx, mount, p.path, 0)
	if err != nil {
		return adoptPlan{}, fmt.Errorf("reading %q: %w", p.path, err)
	}
	p.data, p.version = secret.Data, secret.Metadata.Version
	for _, e := range adoptCerts {
		v, ok := p.data[e.cert]
		if !ok {
			continue
		}
		s, _ := v.(string)
		cert, err := firstCert(s)
		if err != nil {
			return adoptPlan{}, fmt.Errorf("%s: %s: %w", p.path, e.cert, err)
		}
		if cert.CheckSignatureFrom(ca) == nil {
			continue
		}
		delete(p.data, e.cert)
		p.changes = append(p.changes, adoptChange{p.path, e.cert, adoptRemove, "not issued by PKI mount " + opts.pkiMount})
		for _, k := range e.with {
			if _, ok := p.data[k]; ok {
				delete(p.data, k)
				p.changes = append(p.changes, adoptChange{p.path, k, adoptRemove, "goes with " + e.cert})
			}
		}
	}
	return p, nil
}

// firstCert parses the first certificate of a PEM bundle; haproxy's bundles
// carry the private key in the same value.
func firstCert(bundle string) (*x509.Certificate, error) {
	rest := []byte(bundle)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return nil, errors.New("no PEM certificate")
		}
		if block.Type == "CERTIFICATE" {
			return x509.ParseCertificate(block.Bytes)
		}
	}
}

func adoptLabel(action string, opts adoptOptions) string {
	switch {
	case action == adoptSkip:
		return action
	case opts.dryRun || opts.verify:
		return "would " + action
	}
	return action + "d"
}

func adoptVerb(opts adoptOptions) string {
	if opts.dryRun || opts.verify {
		return "pending"
	}
	return "made"
}
