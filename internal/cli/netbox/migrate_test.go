package netboxcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ftarasenko/koc/internal/migration"
	"github.com/ftarasenko/koc/internal/netbox"
	"github.com/ftarasenko/koc/internal/netbox/netboxtest"
	"github.com/ftarasenko/koc/internal/output"
)

func seed(s *netboxtest.Server, mtu string) {
	site := s.Add("dcim/sites", netbox.Object{"name": "Site 1", "slug": "site-1"})
	dev := s.Add("dcim/devices", netbox.Object{"name": "node-1", "site": netboxtest.Ref(site), "tenant": nil})
	s.Add("dcim/interfaces", netbox.Object{"name": "eth0", "device": netboxtest.Ref(dev), "mtu": json.Number(mtu)})
}

func clients(t *testing.T, src, dst *netboxtest.Server) (*netbox.Client, *netbox.Client) {
	t.Helper()
	sc, err := netbox.New(netbox.Config{URL: src.URL, Token: src.Token})
	if err != nil {
		t.Fatal(err)
	}
	dc, err := netbox.New(netbox.Config{URL: dst.URL, Token: dst.Token})
	if err != nil {
		t.Fatal(err)
	}
	return sc, dc
}

func run(t *testing.T, src, dst *netboxtest.Server, opts migrateOptions) ([]map[string]any, error) {
	t.Helper()
	sc, dc := clients(t, src, dst)
	var buf bytes.Buffer
	err := runMigrate(context.Background(), sc, dc, &output.Options{Format: output.FormatJSON}, opts, &buf)
	var rows []map[string]any
	if buf.Len() > 0 {
		if jerr := json.Unmarshal(buf.Bytes(), &rows); jerr != nil {
			t.Fatalf("output: %v\n%s", jerr, buf.String())
		}
	}
	return rows, err
}

func TestMigrateDryRun(t *testing.T) {
	src, dst := netboxtest.New(t, "4.3.5"), netboxtest.New(t, "4.6.0")
	seed(src, "1500")
	seed(dst, "9000")
	src.Add("dcim/sites", netbox.Object{"name": "Site 2", "slug": "site-2"})
	src.Add("users/tokens", netbox.Object{"name": "t"})
	state := t.TempDir()

	rows, err := run(t, src, dst, migrateOptions{dryRun: true, state: state})
	if err != nil {
		t.Fatal(err)
	}
	byEP := map[string]map[string]any{}
	for _, r := range rows {
		byEP[r["Endpoint"].(string)] = r
	}
	if r := byEP["dcim/sites"]; r["Create"] != 1.0 || r["Up to date"] != 1.0 {
		t.Errorf("sites row %v", r)
	}
	if r := byEP["dcim/interfaces"]; r["Update"] != 1.0 {
		t.Errorf("interfaces row %v", r)
	}
	if r := byEP["users/tokens"]; r["Source"] != 1.0 || !strings.HasPrefix(r["Note"].(string), "not moved") {
		t.Errorf("tokens row %v", r)
	}
	if dst.Requests[http.MethodPost]+dst.Requests[http.MethodPatch] > 0 {
		t.Error("--dry-run wrote to the destination")
	}
	info, err := os.Stat(filepath.Join(state, "snapshot", "dcim__sites.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("snapshot file: %v %v", info, err)
	}
	if data, err := os.ReadFile(filepath.Join(state, "snapshot", "dcim__racks.json")); err != nil || string(data) != "[]" {
		t.Errorf("empty endpoint saved as %q, %v; want []", data, err)
	}
	if _, err := os.Stat(filepath.Join(state, "snapshot", "users__tokens.json")); err == nil {
		t.Error("tokens were saved in the snapshot")
	}

	rows, err = run(t, src, dst, migrateOptions{dryRun: true, objects: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("--objects rows %v; want the new site and the interface update", rows)
	}
	for _, r := range rows {
		if r["Object"] == "node-1 / eth0" && (r["Action"] != "update" || r["Detail"] != "mtu") {
			t.Errorf("interface row %v", r)
		}
	}
}

func TestMigrateRefusals(t *testing.T) {
	src, dst := netboxtest.New(t, "4.3.5"), netboxtest.New(t, "4.6.0")
	src.Plugins = []string{"acme"}
	if _, err := run(t, src, dst, migrateOptions{dryRun: true}); err == nil || !strings.Contains(err.Error(), "plugins/acme") {
		t.Errorf("plugin: %v", err)
	}
	src.Plugins = nil

	dst.Requests[http.MethodGet] = 0
	for _, v := range []string{"4.3.0", "4.5.1"} {
		dst.Version = v
		if _, err := run(t, src, dst, migrateOptions{dryRun: true}); err == nil {
			t.Errorf("destination %s accepted", v)
		}
	}
	if dst.Requests[http.MethodGet] > 2 {
		t.Errorf("%d destination reads; a refused pair must stop after the status", dst.Requests[http.MethodGet])
	}
}

func TestMigrateApply(t *testing.T) {
	src, dst := netboxtest.New(t, "4.3.5"), netboxtest.New(t, "4.6.0")
	seed(src, "1500")
	dst.FailWrites["dcim/interfaces"] = 1
	_, err := run(t, src, dst, migrateOptions{})
	if err == nil || !strings.Contains(err.Error(), "run the command again") {
		t.Fatalf("a failed write: %v", err)
	}
	before := dst.Requests["POST"] + dst.Requests["PATCH"]
	rows, err := run(t, src, dst, migrateOptions{verify: true})
	if err == nil || len(rows) != 1 || rows[0]["Object"] != "node-1 / eth0" || rows[0]["Action"] != "create" {
		t.Errorf("verify after the failure: %v %v; want the interface left to create", rows, err)
	}
	if dst.Requests["POST"]+dst.Requests["PATCH"] != before {
		t.Error("--verify wrote")
	}
	rows, err = run(t, src, dst, migrateOptions{objects: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0]["Object"] != "node-1 / eth0" || rows[0]["Action"] != "created" {
		t.Errorf("rerun rows %v; want only the interface the first run failed on", rows)
	}
	if rows, err = run(t, src, dst, migrateOptions{verify: true}); err != nil || len(rows) != 0 {
		t.Errorf("verify after the rerun: %v %v", rows, err)
	}
}

func TestUnmatchedSourceIsPartial(t *testing.T) {
	src, dst := netboxtest.New(t, "4.3.5"), netboxtest.New(t, "4.6.0")
	src.Add("dcim/sites", netbox.Object{"name": "no slug"})
	rows, err := run(t, src, dst, migrateOptions{objects: true, dryRun: true})
	if err != nil || len(rows) != 1 || rows[0]["Action"] != "no key" {
		t.Fatalf("dry run: rows=%v err=%v", rows, err)
	}
	if _, err = run(t, src, dst, migrateOptions{objects: true}); !errors.Is(err, migration.ErrPartial) {
		t.Fatalf("err=%v", err)
	}
}

func TestVerifyChecksMediaContent(t *testing.T) {
	for _, mode := range []string{"changed", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			src, dst := netboxtest.New(t, "4.3.5"), netboxtest.New(t, "4.3.5")
			for _, s := range []*netboxtest.Server{src, dst} {
				m := s.Add("dcim/manufacturers", netbox.Object{"name": "Example", "slug": "example"})
				s.Add("dcim/device-types", netbox.Object{"model": "Router", "slug": "router", "manufacturer": netboxtest.Ref(m), "front_image": s.URL + "/media/front.png"})
			}
			src.AddFile("/media/front.png", []byte("source"))
			if mode == "changed" {
				dst.AddFile("/media/front.png", []byte("destination"))
			}
			rows, err := run(t, src, dst, migrateOptions{verify: true})
			if err == nil || len(rows) != 1 {
				t.Fatalf("rows %v, error %v", rows, err)
			}
			want := string(netbox.ActionUpdate)
			if mode == "unreadable" {
				want = string(netbox.ActionUnchecked)
			}
			if rows[0]["Action"] != want {
				t.Fatalf("row %v", rows[0])
			}
			if dst.Requests[http.MethodPost]+dst.Requests[http.MethodPatch] != 0 {
				t.Fatal("verify wrote")
			}
		})
	}
}

func TestSnapshotTightensExistingPermissions(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "snapshot")
	if err := os.Mkdir(base, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "meta.json")
	if err := os.WriteFile(file, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveSnapshot(dir, "4.3.5", nil); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{base: 0o700, file: 0o600} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s mode %o; want %o", p, info.Mode().Perm(), want)
		}
	}
}

func TestSnapshotDoesNotFollowSymlinks(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(fmt.Sprint(directory), func(t *testing.T) {
			dir, outside := t.TempDir(), t.TempDir()
			target := filepath.Join(outside, "private")
			if err := os.WriteFile(target, []byte("untouched"), 0o644); err != nil {
				t.Fatal(err)
			}
			base := filepath.Join(dir, "snapshot")
			if directory {
				if err := os.Symlink(outside, base); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(base, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(base, "meta.json")); err != nil {
					t.Fatal(err)
				}
			}
			err := saveSnapshot(dir, "4.3.5", nil)
			if directory && err == nil {
				t.Fatal("accepted symlink snapshot directory")
			}
			data, readErr := os.ReadFile(target)
			if readErr != nil || string(data) != "untouched" {
				t.Fatalf("external target changed: %q %v", data, readErr)
			}
		})
	}
}

func TestModernSourceAssignsExistingIP(t *testing.T) {
	src, dst := netboxtest.New(t, "4.6.0"), netboxtest.New(t, "4.6.0")
	seed(src, "1500")
	group := src.Add("dcim/rack-groups", netbox.Object{"name": "Lab", "slug": "lab"})
	src.Add("dcim/racks", netbox.Object{"name": "Rack", "site": netboxtest.Ref(src.Objects("dcim/sites")[0]), "group": netboxtest.Ref(group)})
	ip := src.Add("ipam/ip-addresses", netbox.Object{"address": "192.0.2.10/24"})
	if _, err := run(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	original := dst.Objects("ipam/ip-addresses")[0]["id"]
	ip["assigned_object_type"] = "dcim.interface"
	ip["assigned_object_id"] = src.Objects("dcim/interfaces")[0]["id"]
	before := dst.Requests[http.MethodPost]
	rows, err := run(t, src, dst, migrateOptions{dryRun: true, objects: true})
	if err != nil || len(rows) != 1 || rows[0]["Action"] != "update" {
		t.Fatalf("plan=%v err=%v", rows, err)
	}
	if _, err := run(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	got := dst.Objects("ipam/ip-addresses")
	if len(got) != 1 || got[0]["id"] != original || got[0]["assigned_object_id"] != dst.Objects("dcim/interfaces")[0]["id"] || dst.Requests[http.MethodPost] != before {
		t.Fatalf("unexpected address: %v", got)
	}
	if rows, err := run(t, src, dst, migrateOptions{verify: true}); err != nil || len(rows) != 0 {
		t.Fatalf("verify=%v err=%v", rows, err)
	}
}

func TestMigrateListsOwnerMembersAsNotMoved(t *testing.T) {
	src, dst := netboxtest.New(t, "4.6.0"), netboxtest.New(t, "4.6.0")
	src.Add("users/owners", netbox.Object{"name": "ops", "users": []any{}, "user_groups": []any{}})
	rows, err := run(t, src, dst, migrateOptions{dryRun: true, state: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r["Endpoint"] == "users/owners" {
			if note, _ := r["Note"].(string); !strings.Contains(note, "not moved: users, user_groups") {
				t.Errorf("owners row %v", r)
			}
			return
		}
	}
	t.Fatalf("no owners row in %v", rows)
}
