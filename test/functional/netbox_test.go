//go:build functional

package functional

import (
	"strings"
	"testing"

	"github.com/ftarasenko/koc/internal/netbox"
	"github.com/ftarasenko/koc/internal/netbox/netboxtest"
)

// koc's NetBox path end to end: the real binary planning and making a move
// between two internal/netbox/netboxtest instances. It needs no cloud.

func netboxRunner(src, dst *netboxtest.Server) runner {
	return runner{env: append(baseEnv(),
		"NETBOX_SRC_URL="+src.URL, "NETBOX_SRC_TOKEN="+src.Token,
		"NETBOX_URL="+dst.URL, "NETBOX_TOKEN="+dst.Token)}
}

func TestNetBoxMigrate(t *testing.T) {
	src, dst := netboxtest.New(t, "4.3.5"), netboxtest.New(t, "4.6.0")
	for _, s := range []*netboxtest.Server{src, dst} {
		site := s.Add("dcim/sites", netbox.Object{"name": "Site 1", "slug": "site-1"})
		s.Add("dcim/devices", netbox.Object{"name": "node-1", "site": netboxtest.Ref(site), "tenant": nil})
	}
	src.Add("dcim/sites", netbox.Object{"name": "Site 2", "slug": "site-2"})
	r := netboxRunner(src, dst)

	var rows []map[string]any
	r.json(t, &rows, "netbox", "migrate", "--dry-run", "--objects")
	if len(rows) != 1 || rows[0]["Object"] != "Site 2" || rows[0]["Action"] != "create" {
		t.Errorf("plan %v; want only Site 2 created", rows)
	}

	out := r.ok(t, "netbox", "migrate", "--dry-run", "-f", "value", "-c", "Endpoint", "-c", "Up to date")
	if !strings.Contains(out, "dcim/devices 1") {
		t.Errorf("summary:\n%s", out)
	}
	if dst.Requests["POST"]+dst.Requests["PATCH"]+dst.Requests["DELETE"] > 0 {
		// Checked before the apply below.
		t.Error("--dry-run wrote to the destination")
	}

	if msg := r.fails(t, "netbox", "migrate", "--verify"); !strings.Contains(msg, "differ") {
		t.Errorf("verify before the apply: stderr %q", msg)
	}
	r.json(t, &rows, "netbox", "migrate", "--objects")
	if len(rows) != 1 || rows[0]["Action"] != "created" || len(dst.Objects("dcim/sites")) != 2 {
		t.Errorf("apply %v; want Site 2 created", rows)
	}
	r.ok(t, "netbox", "migrate", "--verify")
	older := netboxtest.New(t, "4.2.0")
	if msg := netboxRunner(src, older).fails(t, "netbox", "migrate", "--dry-run"); !strings.Contains(msg, "older than the source") {
		t.Errorf("older destination: stderr %q", msg)
	}
}

func TestNetBoxPartialExit(t *testing.T) {
	src, dst := netboxtest.New(t, "4.3.5"), netboxtest.New(t, "4.6.0")
	src.Add("dcim/sites", netbox.Object{"name": "unmatched"})
	r := netboxRunner(src, dst)
	res := r.run(t, "netbox", "migrate", "--objects", "-f", "json")
	if res.code != 3 {
		t.Fatalf("exit=%d stderr=%s", res.code, res.stderr)
	}
}
