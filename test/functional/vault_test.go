//go:build functional

package functional

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ftarasenko/koc/internal/vault/vaulttest"
)

// koc's Vault path end to end: the real binary against internal/vault/vaulttest,
// the fake pinned to a real server's answers (docs/verification/
// 2026-09-27-vault-api-probe.md). The kv tests need no cloud and run wherever
// the functional tag builds; TestCredsFromVault also needs a devstack, because
// the openrc it serves has to authenticate somewhere real.

// vaultRunner points koc at s with the given credentials. VAULT_ADDR plus a
// token or an AppRole is what stops koc auto-discovering Vault from Kubernetes.
func vaultRunner(s *vaulttest.Server, creds ...string) runner {
	return runner{env: append(append(baseEnv(), "VAULT_ADDR="+s.URL), creds...)}
}

func seedRegion(s *vaulttest.Server) {
	s.Put("", "secret_v2", "reg/a/openrc", map[string]any{"OS_USERNAME": "admin"})
	s.Put("", "secret_v2", "reg/a/openrc", map[string]any{"OS_USERNAME": "admin", "OS_PASSWORD": "v2"})
	s.Put("", "secret_v2", "reg/b/openrc", map[string]any{"OS_USERNAME": "demo"})
}

// kvKeys decodes `vault kv list -f json` into its key column.
func kvKeys(t *testing.T, r runner, path string) []string {
	t.Helper()
	var rows []map[string]any
	r.json(t, &rows, "vault", "kv", "list", path)
	var keys []string
	for _, row := range rows {
		for _, v := range row {
			if s, ok := v.(string); ok {
				keys = append(keys, s)
			}
		}
	}
	sort.Strings(keys)
	return keys
}

func TestVaultKV_ListAndGet(t *testing.T) {
	s := vaulttest.New(t)
	seedRegion(s)
	r := vaultRunner(s, "VAULT_TOKEN="+s.RootToken)

	if got := kvKeys(t, r, "/reg"); strings.Join(got, ",") != "a/,b/" {
		t.Errorf("kv list /reg = %v, want the two folders with their slash", got)
	}
	var latest, first map[string]any
	r.json(t, &latest, "vault", "kv", "get", "/reg/a/openrc")
	r.json(t, &first, "vault", "kv", "get", "/reg/a/openrc", "--version", "1")
	if latest["OS_PASSWORD"] != "v2" || first["OS_PASSWORD"] != nil {
		t.Errorf("kv get latest = %v, --version 1 = %v", latest, first)
	}
	// Real Vault answers a missing secret and an empty folder with the same
	// 404; both must fail cleanly, not print an empty table.
	r.fails(t, "vault", "kv", "get", "/reg/nope")
	r.fails(t, "vault", "kv", "list", "/nope")

	// A mistyped mount or namespace is also a 404, but one whose body says
	// why; that reason has to reach the operator.
	if msg := r.fails(t, "vault", "kv", "get", "/reg/a/openrc", "--vault-kv-mount", "secret"); !strings.Contains(msg, "no handler for route") {
		t.Errorf("wrong --vault-kv-mount: stderr %q, want vault's reason", msg)
	}
	if msg := r.fails(t, "vault", "kv", "get", "/reg/a/openrc", "--vault-namespace", "nosuch"); !strings.Contains(msg, "namespace not found") {
		t.Errorf("unknown --vault-namespace: stderr %q, want vault's reason", msg)
	}
}

func TestVaultKV_AppRole(t *testing.T) {
	s := vaulttest.New(t)
	seedRegion(s)
	s.AddAppRole("role-1", "secret-1", vaulttest.ReadOnly)

	ok := vaultRunner(s, "VAULT_ROLE_ID=role-1", "VAULT_SECRET_ID=secret-1")
	if got := kvKeys(t, ok, "/reg/b"); strings.Join(got, ",") != "openrc" {
		t.Errorf("kv list with an AppRole = %v", got)
	}

	bad := vaultRunner(s, "VAULT_ROLE_ID=role-1", "VAULT_SECRET_ID=wrong")
	if msg := bad.fails(t, "vault", "kv", "list", "/reg"); !strings.Contains(msg, "invalid role or secret ID") {
		t.Errorf("wrong secret-id: stderr %q, want vault's own message", msg)
	}
}

func TestVaultKV_Copy(t *testing.T) {
	s := vaulttest.New(t)
	seedRegion(s)
	s.AddAppRole("reader", "r", vaulttest.ReadOnly)

	rw := vaultRunner(s, "VAULT_TOKEN="+s.RootToken)
	rw.ok(t, "vault", "kv", "copy", "-r", "/reg", "/copy")
	if got := kvKeys(t, rw, "/copy"); strings.Join(got, ",") != "a/,b/" {
		t.Errorf("after copy -r, /copy = %v", got)
	}
	var got map[string]any
	rw.json(t, &got, "vault", "kv", "get", "/copy/a/openrc")
	if got["OS_PASSWORD"] != "v2" {
		t.Errorf("copy carried %v, want the latest version", got)
	}
	rw.ok(t, "vault", "kv", "copy", "-r", "--verify", "/reg", "/copy")
	s.Put("", "secret_v2", "copy/a/openrc", map[string]any{"OS_PASSWORD": "changed"})
	if res := rw.run(t, "vault", "kv", "copy", "-r", "--verify", "/reg", "/copy"); res.code != 3 || !strings.Contains(res.stderr, "1 secret(s) differ") {
		t.Errorf("verify after drift: exit %d, stderr %q", res.code, res.stderr)
	}

	ro := vaultRunner(s, "VAULT_ROLE_ID=reader", "VAULT_SECRET_ID=r")
	if msg := ro.fails(t, "vault", "kv", "copy", "/reg/b/openrc", "/copy/denied"); !strings.Contains(msg, "permission denied") {
		t.Errorf("copy with a read-only role: stderr %q, want permission denied", msg)
	}
}

// export seals every secret to a public key; decrypt, with the private key and
// no Vault at all, must give back exactly what was stored.
func TestVaultKV_ExportDecryptRoundTrip(t *testing.T) {
	s := vaulttest.New(t)
	seedRegion(s)
	dir := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPath := writeFile(t, dir, "recipient.pem", string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub})))
	privPath := writeFile(t, dir, "identity.pem", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	report := filepath.Join(dir, "report.xml")

	r := vaultRunner(s, "VAULT_TOKEN="+s.RootToken)
	r.ok(t, "vault", "kv", "export", "/reg", "--recipient", pubPath, "-o", report)

	var rows []map[string]any
	runner{env: baseEnv()}.json(t, &rows, "vault", "kv", "decrypt", report, "--identity", privPath)
	found := map[string]bool{}
	for _, row := range rows {
		found[strings.Join([]string{str(row["Path"]), str(row["Key"]), str(row["Value"])}, " ")] = true
	}
	for _, want := range []string{"reg/a/openrc OS_PASSWORD v2", "reg/b/openrc OS_USERNAME demo"} {
		if !found[want] {
			t.Errorf("decrypted report lacks %q; got %v", want, rows)
		}
	}
}

// keyPair writes a fresh RSA key pair as PEM files and returns their paths.
func keyPair(t *testing.T, dir string) (pubPath, privPath string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubPath = writeFile(t, dir, "recipient.pem", string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub})))
	privPath = writeFile(t, dir, "identity.pem", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	return pubPath, privPath
}

// A deployment exported from one Vault comes back, byte for byte, in another one
// under a new name: the move between two releases' Vaults. The ssl_certificates
// secret goes through its per-key cases and must keep multi-line values.
func TestVaultKV_ImportIntoAnotherVault(t *testing.T) {
	const pemBody = "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"
	src := vaulttest.New(t)
	src.Put("", "secret_v2", "deployments/old/passwords_yml", map[string]any{"keystone_admin_password": "pw-1", "db_password": "pw-2"})
	src.Put("", "secret_v2", "deployments/old/openrc", map[string]any{"OS_USERNAME": "admin", "OS_AUTH_URL": "http://keystone.example:5000/v3"})
	src.Put("", "secret_v2", "deployments/old/ssl_certificates", map[string]any{"backend_pem": pemBody, "unused": ""})
	dst := vaulttest.New(t)

	dir := t.TempDir()
	pubPath, privPath := keyPair(t, dir)
	report := filepath.Join(dir, "export.xml")
	vaultRunner(src, "VAULT_TOKEN="+src.RootToken).
		ok(t, "vault", "kv", "export", "/deployments/old", "--recipient", pubPath, "-o", report)

	rw := vaultRunner(dst, "VAULT_TOKEN="+dst.RootToken)
	args := []string{"vault", "kv", "import", report, "--identity", privPath, "--src-prefix", "deployments/old", "--dst-prefix", "deployments/new"}

	rw.ok(t, append(args, "--dry-run")...)
	if msg := rw.fails(t, "vault", "kv", "list", "/deployments"); !strings.Contains(msg, "no keys") {
		t.Fatalf("--dry-run wrote something: %q", msg)
	}

	if out := rw.ok(t, args...); !strings.Contains(out, "deployments/new/passwords_yml") {
		t.Errorf("import table lacks the destination:\n%s", out)
	}
	var got map[string]any
	rw.json(t, &got, "vault", "kv", "get", "/deployments/new/passwords_yml")
	if got["keystone_admin_password"] != "pw-1" || got["db_password"] != "pw-2" {
		t.Errorf("passwords_yml came back as %v", got)
	}
	rw.json(t, &got, "vault", "kv", "get", "/deployments/new/ssl_certificates")
	if got["backend_pem"] != pemBody {
		t.Errorf("ssl certificate came back as %q, want %q", got["backend_pem"], pemBody)
	}
	if v, ok := got["unused"]; !ok || v != "" {
		t.Errorf("the empty ssl value came back as %v", got)
	}

	// A second import keeps what is there with --skip-existing, and a wrong key
	// opens nothing.
	rw.ok(t, append(args, "--skip-existing")...)
	_, otherPriv := keyPair(t, t.TempDir())
	if msg := rw.fails(t, "vault", "kv", "import", report, "--identity", otherPriv); msg == "" {
		t.Error("an unrelated key opened the report")
	}
}

// The cleartext report an older release's vault-helper.py wrote is read only
// when the operator says so, and lands remapped in the new Vault.
func TestVaultKV_ImportLegacyReport(t *testing.T) {
	legacy := `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="vault:deployments/ks2025" tests="2" failures="0" skipped="1">
  <testcase classname="vault.kv" name="deployments/ks2025/passwords_yml" time="0.001">
    <system-out>{"keystone_admin_password": "legacy-pw"}</system-out>
  </testcase>
  <testcase classname="vault.kv" name="deployments/ks2025/empty" time="0.001">
    <skipped message="empty secret"/>
  </testcase>
</testsuite>`
	report := writeFile(t, t.TempDir(), "legacy.xml", legacy)
	dst := vaulttest.New(t)
	rw := vaultRunner(dst, "VAULT_TOKEN="+dst.RootToken)

	msg := rw.fails(t, "vault", "kv", "import", report)
	if !strings.Contains(msg, "--allow-plaintext") {
		t.Errorf("a cleartext report was not refused with its flag: %q", msg)
	}
	if strings.Contains(msg, "legacy-pw") {
		t.Errorf("the refusal leaks a secret: %q", msg)
	}
	if msg := rw.fails(t, "vault", "kv", "list", "/deployments"); !strings.Contains(msg, "no keys") {
		t.Fatalf("the refused import wrote something: %q", msg)
	}

	rw.ok(t, "vault", "kv", "import", report, "--allow-plaintext", "--src-prefix", "deployments/ks2025", "--dst-prefix", "deployments/ks2026")
	var got map[string]any
	rw.json(t, &got, "vault", "kv", "get", "/deployments/ks2026/passwords_yml")
	if got["keystone_admin_password"] != "legacy-pw" {
		t.Errorf("legacy secret came back as %v", got)
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// TestCredsFromVault serves devstack's own openrc from the fake Vault and has
// koc authenticate to the real Keystone with it — once as devstack writes it
// (domains by ID, the case that used to fail) and once with domains by name.
func TestCredsFromVault(t *testing.T) {
	c := ft(t)
	rc := openrcMap(c)

	var want []map[string]any
	defaultRunner(c).json(t, &want, "network", "list")

	byName := map[string]any{}
	for k, v := range rc {
		byName[k] = v
	}
	delete(byName, "OS_USER_DOMAIN_ID")
	delete(byName, "OS_PROJECT_DOMAIN_ID")
	byName["OS_USER_DOMAIN_NAME"] = "Default"
	byName["OS_PROJECT_DOMAIN_NAME"] = "Default"

	for name, secret := range map[string]map[string]any{"domain IDs": rc, "domain names": byName} {
		t.Run(name, func(t *testing.T) {
			s := vaulttest.New(t)
			s.Put("", "secret_v2", "koc-ft/openrc", secret)
			s.AddAppRole("role-1", "secret-1", vaulttest.ReadOnly)

			var got []map[string]any
			vaultRunner(s, "VAULT_ROLE_ID=role-1", "VAULT_SECRET_ID=secret-1").
				json(t, &got, "--creds-from-vault", "/koc-ft/openrc", "network", "list")
			if ids(got) != ids(want) {
				t.Errorf("networks through --creds-from-vault = %s, want %s", ids(got), ids(want))
			}
		})
	}
}

// openrcMap is openrc.env as a secret body: the authentication variables only.
func openrcMap(c *cloud) map[string]any {
	m := map[string]any{}
	for _, kv := range c.Openrc {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "OS_AUTH_URL", "OS_USERNAME", "OS_PASSWORD", "OS_PROJECT_NAME", "OS_REGION_NAME",
			"OS_USER_DOMAIN_ID", "OS_PROJECT_DOMAIN_ID", "OS_USER_DOMAIN_NAME", "OS_PROJECT_DOMAIN_NAME":
			m[k] = v
		}
	}
	return m
}

// ids is the sorted ID column of a -f json listing, for comparing two runs.
func ids(rows []map[string]any) string {
	var out []string
	for _, r := range rows {
		out = append(out, str(r["ID"]))
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// selfSignedCA returns a CA certificate in PEM; one stands for the new LCM's
// PKI and one for the CA of the LCM the region came from.
func selfSignedCA(t *testing.T, cn string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestVaultRegion_Adopt(t *testing.T) {
	lcm := selfSignedCA(t, "new LCM")
	s := vaulttest.New(t, vaulttest.WithPKIMount("installer", lcm))
	s.Put("", "secret_v2", "lcm/secrets/accounts", map[string]any{
		"nexus_admin_password": "n", "gitlab_ks_admin_password": "g", "gitlab_scheduler_bot_password": "b",
	})
	s.Put("", "secret_v2", "lcm/reg/passwords_yml", map[string]any{
		"adminui_nexus_password": "old", "docker_registry_password": "old", "nova_keystone_password": "keep",
	})
	s.Put("", "secret_v2", "lcm/reg/ssl_certificates", map[string]any{
		"haproxy_pem": selfSignedCA(t, "old LCM"), "haproxy_internal_pem": lcm, "libvirt_cakey": "keep",
	})
	r := vaultRunner(s, "VAULT_TOKEN="+s.RootToken, "VAULT_KV_PREFIX=lcm")

	var plan []map[string]any
	r.json(t, &plan, "vault", "region", "adopt", "--dry-run", "reg")
	if len(plan) != 3 {
		t.Errorf("--dry-run planned %d change(s), want the two Nexus passwords and haproxy_pem: %v", len(plan), plan)
	}
	if res := r.run(t, "vault", "region", "adopt", "--verify", "reg"); res.code != 3 || !strings.Contains(res.stderr, "3 change(s) still to make") {
		t.Errorf("verify before adopt: exit %d, stderr %q", res.code, res.stderr)
	}

	r.ok(t, "vault", "region", "adopt", "reg")
	var pw, certs map[string]any
	r.json(t, &pw, "vault", "kv", "get", "reg/passwords_yml")
	r.json(t, &certs, "vault", "kv", "get", "reg/ssl_certificates")
	if pw["adminui_nexus_password"] != "n" || pw["docker_registry_password"] != "n" || pw["nova_keystone_password"] != "keep" {
		t.Errorf("passwords_yml after adopt = %v", pw)
	}
	if _, ok := certs["haproxy_pem"]; ok || certs["haproxy_internal_pem"] == nil || certs["libvirt_cakey"] != "keep" {
		t.Errorf("ssl_certificates after adopt: haproxy_pem present %v, other keys kept %v", ok, certs["libvirt_cakey"] == "keep")
	}
	r.ok(t, "vault", "region", "adopt", "--verify", "reg")
}

func TestVaultRegion_AdoptMissingReplacement(t *testing.T) {
	ca := selfSignedCA(t, "LCM")
	s := vaulttest.New(t, vaulttest.WithPKIMount("installer", ca))
	s.Put("", "secret_v2", "lcm/secrets/accounts", map[string]any{})
	s.Put("", "secret_v2", "lcm/reg/passwords_yml", map[string]any{"adminui_nexus_password": "old"})
	s.Put("", "secret_v2", "lcm/reg/ssl_certificates", map[string]any{})
	r := vaultRunner(s, "VAULT_TOKEN="+s.RootToken, "VAULT_KV_PREFIX=lcm")
	for _, args := range [][]string{{"vault", "region", "adopt", "reg"}, {"vault", "region", "adopt", "--verify", "reg"}} {
		res := r.run(t, args...)
		if res.code != 3 {
			t.Errorf("incomplete adoption exit = %d, want 3; stderr %s", res.code, res.stderr)
		}
	}
	var got map[string]any
	r.json(t, &got, "vault", "kv", "get", "reg/passwords_yml")
	if got["adminui_nexus_password"] != "old" {
		t.Error("missing account replaced existing password")
	}
}
