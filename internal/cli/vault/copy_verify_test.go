package vaultcli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	outcome "github.com/ftarasenko/koc/internal/migration"
	"github.com/ftarasenko/koc/internal/output"
	"github.com/ftarasenko/koc/internal/vault"
	"github.com/ftarasenko/koc/internal/vault/vaulttest"
)

func TestRunKVCopy_Verify(t *testing.T) {
	ctx := context.Background()
	a, b := vaulttest.New(t), vaulttest.New(t)
	a.Put("", "secret_v2", "reg/passwords_yml", map[string]any{"db": "s3cret", "nexus": "old"})
	a.Put("", "secret_v2", "reg/job_key", map[string]any{"key": "k"})
	a.Put("", "secret_v2", "reg/ssl/ca", map[string]any{"pem": "x"})
	b.Put("", "secret_v2", "reg/passwords_yml", map[string]any{"db": "s3cret", "nexus": "new", "extra": "1"})
	b.Put("", "secret_v2", "reg/job_key", map[string]any{"key": "k"})
	src, err := vault.New(ctx, vault.Config{Addr: a.URL, Token: a.RootToken, KVMount: "secret_v2"})
	if err != nil {
		t.Fatal(err)
	}
	dst, err := vault.New(ctx, vault.Config{Addr: b.URL, Token: b.RootToken, KVMount: "secret_v2"})
	if err != nil {
		t.Fatal(err)
	}
	opts := copyOptions{copyFlags: copyFlags{recursive: true, verify: true}, srcPath: "reg", dstPath: "reg", srcDisplay: "reg"}
	o := &output.Options{Format: output.FormatValue}

	var buf bytes.Buffer
	err = runKVCopy(ctx, src, dst, o, opts, &buf)
	if err == nil || !strings.Contains(err.Error(), "2 secret(s) differ") {
		t.Errorf("err = %v; want 2 secrets differing", err)
	}
	if !errors.Is(err, outcome.ErrPartial) {
		t.Errorf("drift error = %v; want ErrPartial", err)
	}
	out := buf.String()
	for _, want := range []string{"reg/passwords_yml 2 differs: extra, nexus", "reg/ssl/ca 1 missing"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "job_key") || strings.Contains(out, "s3cret") || strings.Contains(out, "old") {
		t.Errorf("output lists a matching secret or a value:\n%s", out)
	}
	for _, r := range b.Requests() {
		if r.Method != http.MethodGet && r.Method != "LIST" {
			t.Errorf("--verify sent %s %s to the destination", r.Method, r.Path)
		}
	}

	if err := runKVCopy(ctx, src, src, o, copyOptions{copyFlags: copyFlags{verify: true}, srcPath: "reg/job_key",
		dstPath: "reg/job_key2", srcDisplay: "reg/job_key"}, &buf); err == nil {
		t.Error("verify against a missing secret passed")
	}
	a.Put("", "secret_v2", "reg/job_key2", map[string]any{"key": "k"})
	buf.Reset()
	if err := runKVCopy(ctx, src, src, o, copyOptions{copyFlags: copyFlags{verify: true}, srcPath: "reg/job_key",
		dstPath: "reg/job_key2", srcDisplay: "reg/job_key"}, &buf); err != nil || buf.Len() != 0 {
		t.Errorf("equal secrets: err %v, output %q", err, buf.String())
	}
}

// A listed secret whose latest version was deleted has no current data: the
// copy reports it and goes on, and verify does not count it.
func TestRunKVCopy_SourceLatestDeleted(t *testing.T) {
	ctx := context.Background()
	a, b := vaulttest.New(t), vaulttest.New(t)
	a.Put("", "secret_v2", "reg/live", map[string]any{"k": "v"})
	a.Put("", "secret_v2", "reg/gone", map[string]any{"k": "1"})
	a.SoftDelete("", "secret_v2", "reg/gone")
	src, _ := vault.New(ctx, vault.Config{Addr: a.URL, Token: a.RootToken, KVMount: "secret_v2"})
	dst, _ := vault.New(ctx, vault.Config{Addr: b.URL, Token: b.RootToken, KVMount: "secret_v2"})
	o := &output.Options{Format: output.FormatValue}
	opts := copyOptions{copyFlags: copyFlags{recursive: true}, srcPath: "reg", dstPath: "reg", srcDisplay: "reg"}

	var buf bytes.Buffer
	if err := runKVCopy(ctx, src, dst, o, opts, &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "reg/gone 0 "+statusDeleted) || !strings.Contains(buf.String(), "reg/live 1 "+statusCopied) {
		t.Errorf("output:\n%s", buf.String())
	}
	opts.verify = true
	buf.Reset()
	if err := runKVCopy(ctx, src, dst, o, opts, &buf); err != nil || buf.Len() != 0 {
		t.Errorf("verify: %v\n%s", err, buf.String())
	}
	b.Put("", "secret_v2", "reg/gone", map[string]any{"k": "stale"})
	if err := runKVCopy(ctx, src, dst, o, opts, &buf); err == nil || !strings.Contains(buf.String(), statusDeleted) {
		t.Errorf("verify with a value the source deleted: %v\n%s", err, buf.String())
	}
}
