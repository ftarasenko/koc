package vaultcli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	outcome "github.com/ftarasenko/koc/internal/migration"
	"github.com/ftarasenko/koc/internal/output"
	"github.com/ftarasenko/koc/internal/vault"
	"github.com/ftarasenko/koc/internal/vault/vaulttest"
)

func TestCopyExplicitDeletedAndMissingVersion(t *testing.T) {
	for _, recursive := range []bool{false, true} {
		s, d := vaulttest.New(t), vaulttest.New(t)
		s.Put("", "secret_v2", "root/leaf", map[string]any{"k": "v"})
		s.SoftDelete("", "secret_v2", "root/leaf")
		src, _ := vault.New(t.Context(), vault.Config{Addr: s.URL, Token: s.RootToken})
		dst, _ := vault.New(t.Context(), vault.Config{Addr: d.URL, Token: d.RootToken})
		opts := copyOptions{copyFlags: copyFlags{recursive: recursive}, srcPath: "root/leaf", dstPath: "out", srcDisplay: "root/leaf"}
		if err := runKVCopy(t.Context(), src, dst, &output.Options{}, opts, &bytes.Buffer{}); err != nil {
			t.Errorf("deleted explicit leaf: %v", err)
		}
		opts.srcPath = "root"
		opts.recursive = true
		opts.srcVersion = 9
		if err := runKVCopy(t.Context(), src, dst, &output.Options{}, opts, &bytes.Buffer{}); err == nil {
			t.Error("missing requested version was silently skipped")
		}
	}
}

func TestCopyPreservesLargeJSONNumbers(t *testing.T) {
	s, d := vaulttest.New(t), vaulttest.New(t)
	s.Put("", "secret_v2", "leaf", map[string]any{"n": json.Number("9007199254740993")})
	d.Put("", "secret_v2", "leaf", map[string]any{"n": json.Number("9007199254740992")})
	src, _ := vault.New(t.Context(), vault.Config{Addr: s.URL, Token: s.RootToken})
	dst, _ := vault.New(t.Context(), vault.Config{Addr: d.URL, Token: d.RootToken})
	opts := copyOptions{copyFlags: copyFlags{verify: true}, srcPath: "leaf", dstPath: "leaf", srcDisplay: "leaf"}
	if err := runKVCopy(t.Context(), src, dst, &output.Options{}, opts, &bytes.Buffer{}); !errors.Is(err, outcome.ErrPartial) {
		t.Errorf("adjacent integers compare equal: %v", err)
	}
	opts.verify = false
	if err := runKVCopy(t.Context(), src, dst, &output.Options{}, opts, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	got, err := dst.ReadKVData(t.Context(), "leaf")
	if err != nil || got["n"] != json.Number("9007199254740993") {
		t.Errorf("copied integer = %v, %v", got["n"], err)
	}
}

func TestRegionAdoptMissingReplacementIsPartial(t *testing.T) {
	s, c := adoptFixture(t)
	s.Put("", "secret_v2", "lcm/secrets/accounts", map[string]any{})
	if _, err := runAdopt(t, c, adoptOpts()); !errors.Is(err, outcome.ErrPartial) {
		t.Errorf("missing replacements: %v", err)
	}
	got, err := c.ReadKVData(t.Context(), "lcm/region1/passwords_yml")
	if err != nil || got["adminui_nexus_password"] != "nexus-old" {
		t.Errorf("old password changed: %v", err)
	}
}

func TestRegionAdoptPreservesConcurrentRotation(t *testing.T) {
	for _, secret := range []string{"passwords_yml", "ssl_certificates"} {
		t.Run(secret, func(t *testing.T) {
			s, _ := adoptFixture(t)
			target, _ := url.Parse(s.URL)
			proxy := httputil.NewSingleHostReverseProxy(target)
			rotated := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1/secret_v2/data/lcm/region1/"+secret && !rotated {
					rotated = true
					s.Put("", "secret_v2", "lcm/region1/"+secret, map[string]any{"concurrent": "newer"})
				}
				proxy.ServeHTTP(w, r)
			}))
			defer server.Close()
			c, err := vault.New(t.Context(), vault.Config{Addr: server.URL, Token: s.RootToken})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := runAdopt(t, c, adoptOpts()); !errors.Is(err, vault.ErrCASConflict) {
				t.Fatalf("concurrent rotation error = %v", err)
			}
			got, err := c.ReadKVData(t.Context(), "lcm/region1/"+secret)
			if err != nil || len(got) != 1 || got["concurrent"] != "newer" {
				t.Errorf("rotation not preserved: %v", err)
			}
		})
	}
}

func TestCopyDestroyedVersion(t *testing.T) {
	s, d := vaulttest.New(t), vaulttest.New(t)
	s.Put("", "secret_v2", "leaf", map[string]any{"k": "v"})
	s.Destroy("", "secret_v2", "leaf")
	src, _ := vault.New(t.Context(), vault.Config{Addr: s.URL, Token: s.RootToken})
	dst, _ := vault.New(t.Context(), vault.Config{Addr: d.URL, Token: d.RootToken})
	opts := copyOptions{copyFlags: copyFlags{srcVersion: 1}, srcPath: "leaf", dstPath: "leaf", srcDisplay: "leaf"}
	if err := runKVCopy(t.Context(), src, dst, &output.Options{}, opts, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if exists, err := dst.HasKV(t.Context(), "secret_v2", "leaf"); err != nil || exists {
		t.Fatalf("destroyed data copied: %v", err)
	}
}

func TestExportImportPreservesLargeJSONNumbers(t *testing.T) {
	s := vaulttest.New(t)
	s.Put("", "secret_v2", "leaf", map[string]any{"n": json.Number("9007199254740993")})
	c, _ := vault.New(t.Context(), vault.Config{Addr: s.URL, Token: s.RootToken})
	var report bytes.Buffer
	if err := runKVExport(t.Context(), c, &testKey.PublicKey, "leaf", &report); err != nil {
		t.Fatal(err)
	}
	rep, err := parseImportReport(bytes.NewReader(report.Bytes()), testKey, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.secrets) != 1 || rep.secrets[0].data["n"] != json.Number("9007199254740993") {
		t.Error("export/import rounded integer")
	}
	var out bytes.Buffer
	if err := runKVDecrypt(bytes.NewReader(report.Bytes()), testKey, &output.Options{Format: output.FormatValue}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "9007199254740993") {
		t.Error("decrypt rounded integer")
	}
}

func TestVerifyDeletedSourceRejectsInvalidDestination(t *testing.T) {
	s, d := vaulttest.New(t), vaulttest.New(t)
	s.Put("", "secret_v2", "gone", map[string]any{"k": "v"})
	s.SoftDelete("", "secret_v2", "gone")
	src, _ := vault.New(t.Context(), vault.Config{Addr: s.URL, Token: s.RootToken})
	for _, cfg := range []vault.Config{{KVMount: "unknown"}, {Namespace: "unknown"}} {
		cfg.Addr, cfg.Token = d.URL, d.RootToken
		dst, err := vault.New(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		opts := copyOptions{copyFlags: copyFlags{verify: true}, srcPath: "gone", dstPath: "out", srcDisplay: "gone"}
		err = runKVCopy(t.Context(), src, dst, &output.Options{}, opts, &bytes.Buffer{})
		if err == nil || vault.NotFoundReason(err) == "" {
			t.Fatalf("invalid destination: %v", err)
		}
	}
}
