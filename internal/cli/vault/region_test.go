package vaultcli

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	outcome "github.com/ftarasenko/koc/internal/migration"
	"github.com/ftarasenko/koc/internal/output"
	"github.com/ftarasenko/koc/internal/vault"
	"github.com/ftarasenko/koc/internal/vault/vaulttest"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

func newTestCA(t *testing.T, name string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return testCA{cert: cert, key: key, pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// leaf returns a haproxy-style bundle: the key first, then the certificate.
func (ca testCA) leaf(t *testing.T, cn string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	kder, _ := x509.MarshalECPrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder})) +
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func adoptFixture(t *testing.T) (*vaulttest.Server, *vault.Client) {
	t.Helper()
	lcm, old := newTestCA(t, "new LCM"), newTestCA(t, "old LCM")
	s := vaulttest.New(t, vaulttest.WithPKIMount("installer", lcm.pem))
	s.Put("", "secret_v2", "lcm/secrets/accounts", map[string]any{
		"nexus_admin_password": "nexus-new", "gitlab_ks_admin_password": "gl-new",
	})
	s.Put("", "secret_v2", "lcm/region1/passwords_yml", map[string]any{
		"adminui_nexus_password": "nexus-old", "docker_registry_password": "nexus-new",
		"adminui_gitlab_password": "gl-old", "adminui_gitlab_scheduler_bot_password": "bot-old",
		"keystone_admin_password": "untouched",
	})
	s.Put("", "secret_v2", "lcm/region1/ssl_certificates", map[string]any{
		"haproxy_pem": old.leaf(t, "external"), "haproxy_internal_pem": lcm.leaf(t, "internal"),
		"backend_pem": old.leaf(t, "backend"), "backend_key_pem": "key", "libvirt_cakey": "own CA",
	})
	c, err := vault.New(t.Context(), vault.Config{Addr: s.URL, Token: s.RootToken, KVMount: "secret_v2"})
	if err != nil {
		t.Fatal(err)
	}
	return s, c
}

func adoptOpts() adoptOptions {
	return adoptOptions{regionPath: "lcm/region1", accountsPath: "lcm/secrets/accounts", pkiMount: "installer"}
}

func runAdopt(t *testing.T, c *vault.Client, opts adoptOptions) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	err := runRegionAdopt(t.Context(), c, &output.Options{Format: "csv"}, opts, &buf)
	return buf.String(), err
}

func TestRegionAdopt_DryRunWritesNothing(t *testing.T) {
	s, c := adoptFixture(t)
	opts := adoptOpts()
	opts.dryRun = true
	out, err := runAdopt(t, c, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"lcm/region1/passwords_yml,adminui_gitlab_password,would update,differs from gitlab_ks_admin_password",
		"lcm/region1/passwords_yml,adminui_gitlab_scheduler_bot_password,skip,lcm/secrets/accounts has no gitlab_scheduler_bot_password",
		"lcm/region1/passwords_yml,adminui_nexus_password,would update,differs from nexus_admin_password",
		"lcm/region1/ssl_certificates,haproxy_pem,would remove,not issued by PKI mount installer",
		"lcm/region1/ssl_certificates,backend_pem,would remove,",
		"lcm/region1/ssl_certificates,backend_key_pem,would remove,goes with backend_pem",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, never := range []string{"docker_registry_password", "haproxy_internal_pem", "libvirt", "nexus-new", "gl-new"} {
		if strings.Contains(out, never) {
			t.Errorf("output mentions %q:\n%s", never, out)
		}
	}
	for _, r := range s.Requests() {
		if r.Method != http.MethodGet {
			t.Errorf("--dry-run sent %s %s", r.Method, r.Path)
		}
	}
}

func TestRegionAdopt_AppliesThenVerifies(t *testing.T) {
	_, c := adoptFixture(t)
	if _, err := runAdopt(t, c, adoptOpts()); !errors.Is(err, outcome.ErrPartial) {
		t.Fatalf("missing replacement: %v", err)
	}
	pw, _ := c.ReadKVData(t.Context(), "lcm/region1/passwords_yml")
	if pw["adminui_nexus_password"] != "nexus-new" || pw["adminui_gitlab_password"] != "gl-new" ||
		pw["adminui_gitlab_scheduler_bot_password"] != "bot-old" || pw["keystone_admin_password"] != "untouched" {
		t.Errorf("passwords_yml after adopt = %v", pw)
	}
	certs, _ := c.ReadKVData(t.Context(), "lcm/region1/ssl_certificates")
	for _, k := range []string{"haproxy_pem", "backend_pem", "backend_key_pem"} {
		if _, ok := certs[k]; ok {
			t.Errorf("ssl_certificates still has %s", k)
		}
	}
	if certs["haproxy_internal_pem"] == nil || certs["libvirt_cakey"] != "own CA" {
		t.Errorf("ssl_certificates lost a key it should keep: %v", certs)
	}

	opts := adoptOpts()
	opts.verify = true
	out, err := runAdopt(t, c, opts)
	if !errors.Is(err, outcome.ErrPartial) {
		t.Errorf("drift error = %v; want ErrPartial", err)
	}
	if err == nil || !strings.Contains(out, "gitlab_scheduler_bot_password") || strings.Contains(out, "would") {
		t.Errorf("verify after adopt: err %v, out:\n%s", err, out)
	}
}

func TestRegionAdopt_VerifyCleanRegion(t *testing.T) {
	s, c := adoptFixture(t)
	s.Put("", "secret_v2", "lcm/secrets/accounts", map[string]any{
		"nexus_admin_password": "nexus-new", "gitlab_ks_admin_password": "gl-new", "gitlab_scheduler_bot_password": "bot-new",
	})
	if _, err := runAdopt(t, c, adoptOpts()); err != nil {
		t.Fatal(err)
	}
	opts := adoptOpts()
	opts.verify = true
	if out, err := runAdopt(t, c, opts); err != nil || out != "" {
		t.Errorf("verify on an adopted region: err %v, out %q", err, out)
	}
}

func TestRegionAdopt_Errors(t *testing.T) {
	_, c := adoptFixture(t)
	opts := adoptOpts()
	opts.dryRun, opts.verify = true, true
	if _, err := runAdopt(t, c, opts); err == nil {
		t.Error("--dry-run with --verify: no error")
	}
	opts = adoptOpts()
	opts.pkiMount = "nosuch"
	if _, err := runAdopt(t, c, opts); err == nil || !strings.Contains(err.Error(), `PKI mount "nosuch"`) {
		t.Errorf("unknown PKI mount: %v", err)
	}
	opts = adoptOpts()
	opts.regionPath = "lcm/nosuch"
	if _, err := runAdopt(t, c, opts); err == nil || !strings.Contains(err.Error(), "lcm/nosuch/passwords_yml") {
		t.Errorf("missing region: %v", err)
	}
}
