package vaultcli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/ftarasenko/koc/internal/auth"
	"github.com/ftarasenko/koc/internal/output"
	"github.com/ftarasenko/koc/internal/vault"
)

// legacyReport is what an older release's vault-helper.py wrote: the same
// structure as koc's report, with the secrets in cleartext.
const legacyReport = `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="vault:old/dev" tests="5" failures="0" skipped="2">
  <testcase classname="vault.kv" name="old/dev/openrc" time="0.001">
    <system-out>{"OS_PASSWORD": "s3cret", "OS_USERNAME": "admin"}</system-out>
  </testcase>
  <testcase classname="vault.kv" name="old/dev/empty" time="0.001">
    <skipped message="empty secret"/>
  </testcase>
  <testcase classname="vault.kv.ssl" name="old/dev/%[1]s:backend_pem" time="0.001">
    <system-out>pem-line-1
pem-line-2</system-out>
  </testcase>
  <testcase classname="vault.kv.ssl" name="old/dev/%[1]s:unused" time="0.001">
    <skipped message="empty value"/>
  </testcase>
</testsuite>`

func legacyXML() string { return strings.ReplaceAll(legacyReport, "%[1]s", sslCertsSecret) }

func importDst(t *testing.T, existing ...string) (*vault.Client, map[string]map[string]any) {
	t.Helper()
	srv, writes := dstVaultFixture(t, existing...)
	c, err := vault.New(context.Background(), vault.Config{Addr: srv.URL, Token: "dst-token", KVMount: "dst_kv"})
	if err != nil {
		t.Fatal(err)
	}
	return c, writes
}

func csvOpts() *output.Options { return &output.Options{Format: output.FormatCSV} }

func TestParseImportReport_Legacy(t *testing.T) {
	rep, err := parseImportReport(strings.NewReader(legacyXML()), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.secrets) != 2 {
		t.Fatalf("secrets = %d, want 2: %+v", len(rep.secrets), rep.secrets)
	}
	if rep.secrets[0].path != "old/dev/openrc" || rep.secrets[1].path != "old/dev/"+sslCertsSecret {
		t.Errorf("paths = %q, %q", rep.secrets[0].path, rep.secrets[1].path)
	}
	wantSSL := map[string]any{"backend_pem": "pem-line-1\npem-line-2", "unused": ""}
	if !reflect.DeepEqual(rep.secrets[1].data, wantSSL) {
		t.Errorf("ssl data = %#v, want %#v", rep.secrets[1].data, wantSSL)
	}
	wantKV := map[string]any{"OS_PASSWORD": "s3cret", "OS_USERNAME": "admin"}
	if !reflect.DeepEqual(rep.secrets[0].data, wantKV) {
		t.Errorf("kv data = %#v, want %#v", rep.secrets[0].data, wantKV)
	}
	if !reflect.DeepEqual(rep.empty, []string{"old/dev/empty"}) {
		t.Errorf("empty = %v", rep.empty)
	}
}

func TestParseImportReport_PlaintextNeedsConsent(t *testing.T) {
	_, err := parseImportReport(strings.NewReader(legacyXML()), nil, false)
	if err == nil || !strings.Contains(err.Error(), "--allow-plaintext") {
		t.Fatalf("err = %v, want a refusal naming --allow-plaintext", err)
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error leaks the secret: %v", err)
	}
}

func TestParseImportReport_Rejections(t *testing.T) {
	var report bytes.Buffer
	if err := runKVExport(context.Background(), exportFixture(t), &testKey.PublicKey, "dev", &report); err != nil {
		t.Fatal(err)
	}
	enc := report.String()

	cases := map[string]struct {
		report string
		priv   bool
		want   string
	}{
		"encrypted without a key": {enc, false, "--identity"},
		"not a report":            {"<nope/>", true, "JUnit"},
		"no cases":                {`<testsuite name="x"></testsuite>`, true, "no secrets"},
		"not json": {`<testsuite><testcase classname="vault.kv" name="a/b"><system-out>plain</system-out></testcase></testsuite>`,
			true, "not a JSON secret"},
		"duplicate": {`<testsuite><testcase classname="vault.kv" name="a/b"><system-out>{"k":"v"}</system-out></testcase>` +
			`<testcase classname="vault.kv" name="a/b"><system-out>{"k":"v"}</system-out></testcase></testsuite>`, true, "twice"},
		"ssl after whole secret": {`<testsuite><testcase classname="vault.kv" name="a/b"><system-out>{"k":"v"}</system-out></testcase>` +
			`<testcase classname="vault.kv.ssl" name="a/b:k"><system-out>x</system-out></testcase></testsuite>`, true, "both a whole secret"},
		"ssl key twice": {`<testsuite><testcase classname="vault.kv.ssl" name="a/b:k"><system-out>x</system-out></testcase>` +
			`<testcase classname="vault.kv.ssl" name="a/b:k"><system-out>y</system-out></testcase></testsuite>`, true, "twice"},
		"bad ssl name": {`<testsuite><testcase classname="vault.kv.ssl" name="nocolon"><system-out>x</system-out></testcase></testsuite>`,
			true, "<path>:<key>"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			k := testKey
			if !tc.priv {
				k = nil
			}
			_, err := parseImportReport(strings.NewReader(tc.report), k, true)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// A payload moved to another case must not open: the case name is its AAD.
func TestParseImportReport_MovedPayloadFails(t *testing.T) {
	var report bytes.Buffer
	if err := runKVExport(context.Background(), exportFixture(t), &testKey.PublicKey, "dev", &report); err != nil {
		t.Fatal(err)
	}
	moved := strings.Replace(report.String(), `name="dev/openrc"`, `name="dev/other"`, 1)
	if _, err := parseImportReport(strings.NewReader(moved), testKey, false); err == nil {
		t.Fatal("a payload under a renamed case opened")
	}
}

func TestImportTarget(t *testing.T) {
	cases := []struct {
		path, src, dst, want, err string
	}{
		{"dev/openrc", "", "", "dev/openrc", ""},
		{"old/dev/openrc", "old", "new", "new/dev/openrc", ""},
		{"old/dev/openrc", "/old/", "/new/", "new/dev/openrc", ""},
		{"old/dev/openrc", "old/dev", "", "openrc", ""},
		{"old/dev/openrc", "", "new", "new/old/dev/openrc", ""},
		{"older/x", "old", "new", "", "not under --src-prefix"},
		{"old", "old", "", "", "empty destination"},
		{"../etc/x", "", "", "", "unsafe"},
		{"a//b", "", "", "", "unsafe"},
	}
	for _, c := range cases {
		got, err := importTarget(c.path, c.src, c.dst)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("importTarget(%q,%q,%q) err = %v, want %q", c.path, c.src, c.dst, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("importTarget(%q,%q,%q) = %q, %v; want %q", c.path, c.src, c.dst, got, err, c.want)
		}
	}
}

func TestRunKVImport_WritesRemapped(t *testing.T) {
	rep, err := parseImportReport(strings.NewReader(legacyXML()), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	dst, writes := importDst(t)
	var out bytes.Buffer
	f := importFlags{srcPrefix: "old", dstPrefix: "new"}
	if err := runKVImport(context.Background(), dst, rep, csvOpts(), f, &out); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 2 {
		t.Fatalf("writes = %v", writes)
	}
	if got := writes["new/dev/openrc"]["OS_PASSWORD"]; got != "s3cret" {
		t.Errorf("openrc password = %v", got)
	}
	if got := writes["new/dev/"+sslCertsSecret]["backend_pem"]; got != "pem-line-1\npem-line-2" {
		t.Errorf("ssl pem = %v", got)
	}
	table := out.String()
	for _, want := range []string{"Source,Destination,Keys,Status", "old/dev/openrc,new/dev/openrc,2,written", "old/dev/empty,new/dev/empty,0,skipped (empty)"} {
		if !strings.Contains(table, want) {
			t.Errorf("table missing %q:\n%s", want, table)
		}
	}
	if strings.Contains(table, "s3cret") {
		t.Errorf("the table leaks a secret value:\n%s", table)
	}
}

func TestRunKVImport_DryRunWritesNothing(t *testing.T) {
	rep, _ := parseImportReport(strings.NewReader(legacyXML()), nil, true)
	dst, writes := importDst(t)
	var out bytes.Buffer
	if err := runKVImport(context.Background(), dst, rep, csvOpts(), importFlags{dryRun: true}, &out); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 0 {
		t.Errorf("dry run wrote %v", writes)
	}
	if !strings.Contains(out.String(), "would write") {
		t.Errorf("table lacks the dry-run status:\n%s", out.String())
	}
}

func TestRunKVImport_SkipExisting(t *testing.T) {
	rep, _ := parseImportReport(strings.NewReader(legacyXML()), nil, true)
	dst, writes := importDst(t, "old/dev/openrc")
	var out bytes.Buffer
	if err := runKVImport(context.Background(), dst, rep, csvOpts(), importFlags{skipExisting: true}, &out); err != nil {
		t.Fatal(err)
	}
	if _, ok := writes["old/dev/openrc"]; ok {
		t.Error("an existing secret was overwritten")
	}
	if _, ok := writes["old/dev/"+sslCertsSecret]; !ok {
		t.Errorf("the missing secret was not written: %v", writes)
	}
	if !strings.Contains(out.String(), "skipped (exists)") {
		t.Errorf("table lacks the skip:\n%s", out.String())
	}
}

// A path outside --src-prefix aborts before the first write.
func TestRunKVImport_BadPrefixWritesNothing(t *testing.T) {
	rep, _ := parseImportReport(strings.NewReader(legacyXML()), nil, true)
	dst, writes := importDst(t)
	err := runKVImport(context.Background(), dst, rep, csvOpts(), importFlags{srcPrefix: "elsewhere"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--src-prefix") {
		t.Fatalf("err = %v", err)
	}
	if len(writes) != 0 {
		t.Errorf("wrote before failing: %v", writes)
	}
}

func TestRunKVImport_CollidingPaths(t *testing.T) {
	rep := &importReport{secrets: []*importSecret{
		{path: "a/x", data: map[string]any{"k": "v"}},
		{path: "b/x", data: map[string]any{"k": "v"}},
	}}
	dst, writes := importDst(t)
	err := runKVImport(context.Background(), dst, rep, csvOpts(), importFlags{srcPrefix: "", dstPrefix: ""}, &bytes.Buffer{})
	if err != nil || len(writes) != 2 {
		t.Fatalf("distinct paths: err = %v, writes = %v", err, writes)
	}

	// Two sources that map to one destination: --src-prefix cannot do that, but a
	// duplicate path in a hand-edited report can.
	rep.secrets[1].path = "a/x"
	dst2, writes2 := importDst(t)
	err = runKVImport(context.Background(), dst2, rep, csvOpts(), importFlags{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "both map to") {
		t.Fatalf("err = %v", err)
	}
	if len(writes2) != 0 {
		t.Errorf("wrote before failing: %v", writes2)
	}
}

func TestRunKVImport_UnreadableNeedsConsent(t *testing.T) {
	var report bytes.Buffer
	if err := runKVExport(context.Background(), exportFixture(t), &testKey.PublicKey, "dev", &report); err != nil {
		t.Fatal(err)
	}
	rep, err := parseImportReport(bytes.NewReader(report.Bytes()), testKey, false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rep.unreadable, []string{"dev/denied"}) {
		t.Fatalf("unreadable = %v", rep.unreadable)
	}

	dst, writes := importDst(t)
	err = runKVImport(context.Background(), dst, rep, csvOpts(), importFlags{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--allow-unreadable") || !strings.Contains(err.Error(), "dev/denied") {
		t.Fatalf("err = %v", err)
	}
	if len(writes) != 0 {
		t.Errorf("wrote before refusing: %v", writes)
	}

	if err := runKVImport(context.Background(), dst, rep, csvOpts(), importFlags{allowUnreadable: true}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if got := writes["dev/openrc"]["OS_USERNAME"]; got != "admin" {
		t.Errorf("round trip lost openrc: %v", writes)
	}
	pem, _ := writes["dev/"+sslCertsSecret]["backend_pem"].(string)
	if !strings.Contains(pem, "cert-body-AAA") {
		t.Errorf("round trip lost the ssl certificate: %v", writes["dev/"+sslCertsSecret])
	}
	if v, ok := writes["dev/"+sslCertsSecret]["unused"]; !ok || v != "" {
		t.Errorf("the empty ssl value was not restored as empty: %v", writes["dev/"+sslCertsSecret])
	}
}

func TestRunKVImport_UnknownColumnWritesNothing(t *testing.T) {
	rep, _ := parseImportReport(strings.NewReader(legacyXML()), nil, true)
	dst, writes := importDst(t)
	o := &output.Options{Format: output.FormatCSV, Columns: []string{"Nope"}}
	if err := runKVImport(context.Background(), dst, rep, o, importFlags{}, &bytes.Buffer{}); err == nil {
		t.Fatal("an unknown column was accepted")
	}
	if len(writes) != 0 {
		t.Errorf("wrote before failing: %v", writes)
	}
}

// importCmd builds "kv import" against a destination Vault fixture.
func importCmd(t *testing.T, args ...string) (*cobra.Command, map[string]map[string]any, *bytes.Buffer) {
	t.Helper()
	auth.ResetBadEnvForTest()
	t.Cleanup(auth.ResetBadEnvForTest)
	srv, writes := dstVaultFixture(t)
	a := &auth.Options{VaultAddr: srv.URL, VaultToken: "dst-token", VaultKVMount: "dst_kv"}
	cmd := newKVImportCommand(a, csvOpts())
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)
	return cmd, writes, &out
}

func writeLegacy(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "report.xml")
	if err := os.WriteFile(p, []byte(legacyXML()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestKVImportCommand_FileWithRemap(t *testing.T) {
	cmd, writes, out := importCmd(t, writeLegacy(t), "--allow-plaintext", "--src-prefix", "/old/", "--dst-prefix", "new")
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := writes["new/dev/openrc"]["OS_PASSWORD"]; got != "s3cret" {
		t.Errorf("openrc password = %v (writes %v)", got, writes)
	}
	if !strings.Contains(out.String(), "old/dev/openrc,new/dev/openrc,2,written") {
		t.Errorf("table:\n%s", out.String())
	}
}

func TestKVImportCommand_Stdin(t *testing.T) {
	cmd, writes, _ := importCmd(t, "-", "--allow-plaintext", "--src-prefix", "old", "--dry-run")
	cmd.SetIn(strings.NewReader(legacyXML()))
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 0 {
		t.Errorf("a dry run wrote %v", writes)
	}
}

func TestKVImportCommand_Identity(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	id := filepath.Join(t.TempDir(), "id.pem")
	if err := os.WriteFile(id, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, writes, _ := importCmd(t, writeLegacy(t), "--identity", id, "--allow-plaintext", "--src-prefix", "old")
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(writes) != 2 {
		t.Errorf("writes = %v", writes)
	}
}

func TestKVImportCommand_Errors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	notPEM := filepath.Join(t.TempDir(), "id.pem")
	if err := os.WriteFile(notPEM, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"missing report", []string{missing}, "opening"},
		{"missing identity", []string{writeLegacy(t), "-i", missing}, "--identity"},
		{"identity not PEM", []string{writeLegacy(t), "-i", notPEM}, "not PEM"},
		{"cleartext without consent", []string{writeLegacy(t)}, "allow-plaintext"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, writes, _ := importCmd(t, tc.args...)
			err := cmd.ExecuteContext(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if len(writes) != 0 {
				t.Errorf("wrote %v", writes)
			}
		})
	}
}

func TestKVImportCommand_BadOutputFormat(t *testing.T) {
	srv, _ := dstVaultFixture(t)
	a := &auth.Options{VaultAddr: srv.URL, VaultToken: "dst-token", VaultKVMount: "dst_kv"}
	cmd := newKVImportCommand(a, &output.Options{Format: "bogus"})
	cmd.SetArgs([]string{writeLegacy(t), "--allow-plaintext"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.ExecuteContext(context.Background()); err == nil {
		t.Fatal("want an output-format error")
	}
}

func TestParseImportReport_SSLFailureIsUnreadable(t *testing.T) {
	rep, err := parseImportReport(strings.NewReader(
		`<testsuite><testcase classname="vault.kv.ssl" name="a/b:k"><failure message="x"/></testcase></testsuite>`), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.unreadable) != 1 || rep.unreadable[0] != "a/b:k" {
		t.Errorf("unreadable = %v", rep.unreadable)
	}
}
