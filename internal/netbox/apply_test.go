package netbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ftarasenko/koc/internal/netbox"
	"github.com/ftarasenko/koc/internal/netbox/netboxtest"
)

type O = netbox.Object

var ref = netboxtest.Ref

func choice(v string) map[string]any { return map[string]any{"value": v, "label": strings.ToUpper(v)} }

// seed fills a source NetBox 4.3 with a region whose objects reference each
// other in every way the apply has to handle.
func seed(s *netboxtest.Server) {
	s.Add("extras/custom-fields", O{"name": "owner", "type": choice("object"), "related_object_type": "tenancy.tenant"})
	tag := s.Add("extras/tags", O{"name": "prod", "slug": "prod"})
	rg := s.Add("dcim/regions", O{"name": "R1", "slug": "r1", "parent": nil})
	sub := s.Add("dcim/regions", O{"name": "R1a", "slug": "r1a", "parent": ref(rg)})
	tn := s.Add("tenancy/tenants", O{"name": "T1", "slug": "t1"})
	site := s.Add("dcim/sites", O{"name": "S1", "slug": "s1", "region": ref(sub), "tenant": ref(tn),
		"status": choice("active"), "tags": []any{ref(tag)}})
	mfr := s.Add("dcim/manufacturers", O{"name": "M", "slug": "m"})
	dt := s.Add("dcim/device-types", O{"model": "DT", "slug": "dt", "manufacturer": ref(mfr)})
	s.Add("dcim/interface-templates", O{"name": "eth0", "device_type": ref(dt), "type": choice("1000base-t")})
	s.Add("dcim/rear-port-templates", O{"name": "R1", "device_type": ref(dt), "type": choice("8p8c")})
	role := s.Add("dcim/device-roles", O{"name": "Compute", "slug": "compute"})
	vc := s.Add("dcim/virtual-chassis", O{"name": "VC1", "master": nil})
	vrf := s.Add("ipam/vrfs", O{"name": "V1", "rd": nil})
	vlan := s.Add("ipam/vlans", O{"name": "VL10", "vid": json.Number("10"), "site": ref(site), "group": nil})

	var devs, eth0s []O
	for i, name := range []string{"d1", "d2"} {
		d := s.Add("dcim/devices", O{"name": name, "site": ref(site), "tenant": ref(tn), "device_type": ref(dt),
			"role": ref(role), "status": choice("active"), "virtual_chassis": ref(vc),
			"vc_position": json.Number([]string{"1", "2"}[i]), "custom_fields": map[string]any{"owner": ref(tn)}})
		devs = append(devs, d)
		// eth0 and R1 come from the type's templates, as NetBox creates them.
		bond := s.Add("dcim/interfaces", O{"name": "bond0", "device": ref(d), "type": choice("lag")})
		eth0s = append(eth0s, s.Add("dcim/interfaces", O{"name": "eth0", "device": ref(d), "type": choice("1000base-t"),
			"lag": ref(bond), "untagged_vlan": ref(vlan), "mode": choice("access"), "tags": []any{ref(tag)}}))
		rp := s.Add("dcim/rear-ports", O{"name": "R1", "device": ref(d), "type": choice("8p8c"), "positions": json.Number("1")})
		s.Add("dcim/front-ports", O{"name": "F1", "device": ref(d), "type": choice("8p8c"),
			"rear_port": ref(rp), "rear_port_position": json.Number("1")})
	}
	ip := s.Add("ipam/ip-addresses", O{"address": "192.0.2.1/24", "vrf": ref(vrf), "status": choice("active"),
		"assigned_object_type": "dcim.interface", "assigned_object_id": eth0s[0]["id"]})
	devs[0]["primary_ip4"] = ref(ip)
	vc["master"] = ref(devs[0])
	s.Add("dcim/cables", O{"label": "c1", "status": choice("connected"),
		"a_terminations": []any{map[string]any{"object_type": "dcim.interface", "object_id": eth0s[0]["id"]}},
		"b_terminations": []any{map[string]any{"object_type": "dcim.interface", "object_id": eth0s[1]["id"]}}})
	s.Add("extras/journal-entries", O{"kind": choice("info"), "comments": "racked",
		"assigned_object_type": "dcim.device", "assigned_object_id": devs[0]["id"]})
	s.AddFile("/media/image-attachments/rack.png", []byte("PNG"))
	s.Add("extras/image-attachments", O{"name": "rack", "object_type": "dcim.site", "object_id": site["id"],
		"image": s.URL + "/media/image-attachments/rack.png"})
}

func pair(t *testing.T) (*netboxtest.Server, *netboxtest.Server, *netbox.Client, *netbox.Client) {
	t.Helper()
	src, dst := netboxtest.New(t, "4.3.5"), netboxtest.New(t, "4.6.0")
	src.ObjectCustomFields["owner"] = "tenancy/tenants"
	dst.ObjectCustomFields["owner"] = "tenancy/tenants"
	seed(src)
	sc, err := netbox.New(netbox.Config{URL: src.URL, Token: src.Token})
	if err != nil {
		t.Fatal(err)
	}
	dc, err := netbox.New(netbox.Config{URL: dst.URL, Token: dst.Token})
	if err != nil {
		t.Fatal(err)
	}
	return src, dst, sc, dc
}

func apply(t *testing.T, sc, dc *netbox.Client) *netbox.Plan {
	t.Helper()
	reg, _ := netbox.NewRegistry("4.3")
	snap, counts, err := netbox.Read(context.Background(), sc, reg)
	if err != nil {
		t.Fatal(err)
	}
	p, err := netbox.Apply(context.Background(), reg, sc, dc, "4.3.5", "4.6.0", snap, counts)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// planAfter compares the two sides afresh: after a complete apply nothing differs.
func planAfter(t *testing.T, sc, dc *netbox.Client) *netbox.Plan {
	t.Helper()
	reg, _ := netbox.NewRegistry("4.3")
	a, counts, err := netbox.Read(context.Background(), sc, reg)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := netbox.Read(context.Background(), dc, reg)
	if err != nil {
		t.Fatal(err)
	}
	p, err := netbox.BuildPlan(reg, "4.3.5", "4.6.0", a, b, counts)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func requireConverged(t *testing.T, sc, dc *netbox.Client) {
	t.Helper()
	for _, c := range planAfter(t, sc, dc).Changes {
		if c.Action != netbox.ActionSame {
			t.Errorf("after apply: %s %s %s %s", c.Endpoint, c.Object, c.Action, c.Detail)
		}
	}
}

func TestApplyMovesObjectsAndRelations(t *testing.T) {
	src, dst, sc, dc := pair(t)
	p := apply(t, sc, dc)
	for _, c := range p.Changes {
		if c.Action == netbox.ActionFailed || c.Action == netbox.ActionUnresolved {
			t.Errorf("%s %s: %s %s", c.Endpoint, c.Object, c.Action, c.Detail)
		}
	}
	requireConverged(t, sc, dc)

	for _, ep := range []string{"dcim/interfaces", "dcim/rear-ports", "dcim/front-ports", "dcim/devices"} {
		if a, b := len(src.Objects(ep)), len(dst.Objects(ep)); a != b {
			t.Errorf("%s: %d on the source, %d on the destination", ep, a, b)
		}
	}
	d1 := dst.Objects("dcim/devices")[0]
	if ip, _ := d1["primary_ip4"].(map[string]any); ip == nil || ip["display"] != "192.0.2.1/24" {
		t.Errorf("primary_ip4 %v", d1["primary_ip4"])
	}
	if vc := dst.Objects("dcim/virtual-chassis")[0]; vc["master"] == nil {
		t.Error("virtual chassis master not set")
	}
	fp := dst.Objects("dcim/front-ports")[0]
	if rps, _ := fp["rear_ports"].([]any); len(rps) != 1 {
		t.Errorf("front port written in 4.3 form: %v", fp)
	}
	att := dst.Objects("extras/image-attachments")
	if len(att) != 1 || string(dst.File("/media/extras/image-attachments/rack.png")) != "PNG" {
		t.Errorf("image attachment %v", att)
	}
}

func TestApplyTwiceWritesNothing(t *testing.T) {
	_, dst, sc, dc := pair(t)
	apply(t, sc, dc)
	before := dst.Requests[http.MethodPost] + dst.Requests[http.MethodPatch]
	p := apply(t, sc, dc)
	if after := dst.Requests[http.MethodPost] + dst.Requests[http.MethodPatch]; after != before {
		t.Errorf("second apply wrote %d times", after-before)
	}
	for _, c := range p.Changes {
		if c.Action != netbox.ActionSame {
			t.Errorf("second apply: %s %s %s", c.Endpoint, c.Object, c.Action)
		}
	}
}

// A run that fails half way is finished by running it again.
func TestApplyResumesAfterFailure(t *testing.T) {
	_, dst, sc, dc := pair(t)
	dst.FailWrites["dcim/devices"] = 1
	p := apply(t, sc, dc)
	if p.Failed() == 0 {
		t.Fatal("injected failures were not reported")
	}
	var failed []string
	for _, c := range p.Changes {
		if c.Action == netbox.ActionFailed {
			failed = append(failed, c.Endpoint+" "+c.Object+": "+c.Detail)
		}
	}
	if !strings.Contains(strings.Join(failed, "\n"), "not on the destination yet") {
		t.Errorf("dependents of the failed device were not reported:\n%s", strings.Join(failed, "\n"))
	}
	if p := apply(t, sc, dc); p.Failed() != 0 {
		t.Errorf("rerun failed %d", p.Failed())
	}
	requireConverged(t, sc, dc)
}

// Objects already on the destination are matched, not duplicated, and changed where they differ.
func TestApplyOverPartialDestination(t *testing.T) {
	_, dst, sc, dc := pair(t)
	dst.Add("dcim/sites", O{"name": "S1", "slug": "s1", "status": "planned"})
	p := apply(t, sc, dc)
	for _, c := range p.Changes {
		if c.Endpoint == "dcim/sites" && (c.Action != netbox.ActionUpdated || !strings.Contains(c.Detail, "status")) {
			t.Errorf("site: %s %s", c.Action, c.Detail)
		}
	}
	if n := len(dst.Objects("dcim/sites")); n != 1 {
		t.Errorf("%d sites on the destination", n)
	}
	requireConverged(t, sc, dc)
}

// A {module} template in a bay with no position: 4.3 installed it, 4.6 refuses
// to replicate it, so the module's components come from the source.
func TestApplyModuleWithPlaceholderTemplate(t *testing.T) {
	src, dst, sc, dc := pair(t)
	d1 := src.Objects("dcim/devices")[0]
	mfr := src.Objects("dcim/manufacturers")[0]
	mt := src.Add("dcim/module-types", O{"model": "NIC", "manufacturer": ref(mfr)})
	src.Add("dcim/interface-templates", O{"name": "nic{module}", "module_type": ref(mt), "type": choice("10gbase-x-sfpp")})
	src.Add("dcim/interface-templates", O{"name": "mgmt", "module_type": ref(mt), "type": choice("1000base-t")})
	bay := src.Add("dcim/module-bays", O{"name": "bay1", "device": ref(d1), "position": ""})
	mod := src.Add("dcim/modules", O{"device": ref(d1), "module_bay": ref(bay), "module_type": ref(mt), "status": choice("active")})
	for _, n := range []string{"nic", "mgmt"} {
		src.Add("dcim/interfaces", O{"name": n, "device": ref(d1), "module": ref(mod), "type": choice("1000base-t")})
	}

	for _, c := range apply(t, sc, dc).Changes {
		if c.Action == netbox.ActionFailed {
			t.Errorf("%s %s: %s", c.Endpoint, c.Object, c.Detail)
		}
	}
	requireConverged(t, sc, dc)
	if n := len(dst.Objects("dcim/modules")); n != 1 {
		t.Errorf("%d modules on the destination; want 1", n)
	}
	if a, b := len(src.Objects("dcim/interfaces")), len(dst.Objects("dcim/interfaces")); a != b {
		t.Errorf("interfaces: %d on the source, %d on the destination", a, b)
	}
}

func TestApplyLeavesNullFieldsOutOnCreate(t *testing.T) {
	src, dst, sc, dc := pair(t)
	prop := src.Add("vpn/ike-proposals", O{"name": "p1"})
	src.Add("vpn/ike-policies", O{"name": "v2", "version": O{"value": 2, "label": "IKEv2"}, "mode": nil, "proposals": []any{ref(prop)}})

	for _, c := range apply(t, sc, dc).Changes {
		if c.Action == netbox.ActionFailed {
			t.Errorf("%s %s: %s", c.Endpoint, c.Object, c.Detail)
		}
	}
	requireConverged(t, sc, dc)
	if n := len(dst.Objects("vpn/ike-policies")); n != 1 {
		t.Errorf("%d IKE policies on the destination; want 1", n)
	}
}

func TestApplyDeviceTypeImages(t *testing.T) {
	src, dst, sc, dc := pair(t)
	mfr := src.Objects("dcim/manufacturers")[0]
	src.AddFile("/media/devicetype-images/front.png", []byte("FRONT"))
	src.Add("dcim/device-types", O{"model": "imaged", "slug": "imaged", "manufacturer": ref(mfr),
		"front_image": src.URL + "/media/devicetype-images/front.png", "rear_image": nil})

	for _, c := range apply(t, sc, dc).Changes {
		if c.Action == netbox.ActionFailed {
			t.Errorf("%s %s: %s", c.Endpoint, c.Object, c.Detail)
		}
	}
	requireConverged(t, sc, dc)
	if got := string(dst.File("/media/dcim/device-types/front.png")); got != "FRONT" {
		t.Errorf("front image on the destination: %q", got)
	}
}

func TestApplyMediaBehindLogin(t *testing.T) {
	src, dst, sc, dc := pair(t)
	src.MediaLoginRequired = true
	mfr := src.Objects("dcim/manufacturers")[0]
	src.Add("dcim/device-types", O{"model": "imaged", "slug": "imaged", "manufacturer": ref(mfr),
		"front_image": src.URL + "/media/devicetype-images/front.png"})

	failed := 0
	for _, c := range apply(t, sc, dc).Changes {
		if c.Action == netbox.ActionFailed {
			failed++
			if !strings.Contains(c.Detail, "signed-in session") {
				t.Errorf("%s %s: %s", c.Endpoint, c.Object, c.Detail)
			}
		}
	}
	if failed == 0 {
		t.Fatal("a login page was taken for the file")
	}

	dir := t.TempDir()
	for name, data := range map[string]string{"devicetype-images/front.png": "FRONT", "image-attachments/rack.png": "PNG"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	withMedia, err := netbox.New(netbox.Config{URL: src.URL, Token: src.Token, MediaDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, withMedia, dc)
	requireConverged(t, withMedia, dc)
	if got := string(dst.File("/media/dcim/device-types/front.png")); got != "FRONT" {
		t.Errorf("front image on the destination: %q", got)
	}
}

// A bay that a module's type gives it exists only once the module is
// installed; the module in that bay comes after it.
func TestApplyNestedModules(t *testing.T) {
	src, dst, sc, dc := pair(t)
	d1 := src.Objects("dcim/devices")[0]
	mfr := src.Objects("dcim/manufacturers")[0]
	carrier := src.Add("dcim/module-types", O{"model": "carrier", "manufacturer": ref(mfr)})
	cpu := src.Add("dcim/module-types", O{"model": "cpu", "manufacturer": ref(mfr)})
	src.Add("dcim/module-bay-templates", O{"name": "sub", "module_type": ref(carrier)})
	slot := src.Add("dcim/module-bays", O{"name": "slot", "device": ref(d1), "position": "1"})
	cm := src.Add("dcim/modules", O{"device": ref(d1), "module_bay": ref(slot), "module_type": ref(carrier), "status": choice("active")})
	sub := src.Add("dcim/module-bays", O{"name": "sub", "device": ref(d1), "module": ref(cm), "position": ""})
	src.Add("dcim/modules", O{"device": ref(d1), "module_bay": ref(sub), "module_type": ref(cpu), "status": choice("active")})

	for range 2 {
		for _, c := range apply(t, sc, dc).Changes {
			if c.Action == netbox.ActionFailed {
				t.Errorf("%s %s: %s", c.Endpoint, c.Object, c.Detail)
			}
		}
	}
	requireConverged(t, sc, dc)
	if a, b := len(src.Objects("dcim/module-bays")), len(dst.Objects("dcim/module-bays")); a != b {
		t.Errorf("module bays: %d on the source, %d on the destination", a, b)
	}
	if a, b := len(src.Objects("dcim/modules")), len(dst.Objects("dcim/modules")); a != b {
		t.Errorf("modules: %d on the source, %d on the destination", a, b)
	}
}

func TestApplyRackReservationGetsTokenUser(t *testing.T) {
	src, dst, sc, dc := pair(t)
	site := src.Objects("dcim/sites")[0]
	rack := src.Add("dcim/racks", O{"name": "R1", "site": ref(site), "status": choice("active")})
	src.Add("dcim/rack-reservations", O{"rack": ref(rack), "units": []any{1, 2}, "description": "held",
		"user": O{"id": 7, "username": "someone"}})

	for _, c := range apply(t, sc, dc).Changes {
		if c.Action == netbox.ActionFailed {
			t.Errorf("%s %s: %s", c.Endpoint, c.Object, c.Detail)
		}
	}
	requireConverged(t, sc, dc)
	if r := dst.Objects("dcim/rack-reservations"); len(r) != 1 || fmt.Sprint(r[0]["user"]) != "1" {
		t.Errorf("reservations on the destination: %v", r)
	}
}

func TestApplyPreservesOtherClusterScope(t *testing.T) {
	src, dst, sc, dc := pair(t)
	ct := src.Add("virtualization/cluster-types", O{"name": "openstack", "slug": "openstack"})
	cl := src.Add("virtualization/clusters", O{"name": "region-a", "type": ref(ct), "status": choice("active")})
	apply(t, sc, dc)
	grp := src.Add("virtualization/cluster-groups", O{"name": "az1", "slug": "az1"})
	cl["group"] = ref(grp)
	before := len(dst.Objects("virtualization/clusters"))
	if before != 1 {
		t.Fatalf("%d clusters on the destination after the first run", before)
	}

	p := planAfter(t, sc, dc)
	for _, c := range p.Changes {
		if c.Endpoint == "virtualization/clusters" && c.Action != netbox.ActionCreate {
			t.Errorf("plan: %s %s %s", c.Object, c.Action, c.Detail)
		}
	}
	for _, c := range apply(t, sc, dc).Changes {
		if c.Action == netbox.ActionFailed {
			t.Errorf("%s %s: %s", c.Endpoint, c.Object, c.Detail)
		}
	}
	requireConverged(t, sc, dc)
	if after := len(dst.Objects("virtualization/clusters")); after != before+1 {
		t.Errorf("clusters on the destination: %d, before the change %d", after, before)
	}
}

func TestApplyUpdatesJSONData(t *testing.T) {
	src, dst, sc, dc := pair(t)
	want := map[string]any{"id": "new", "url": "https://example.com/api/dcim/sites/42/", "servers": []any{"primary", "secondary"}}
	src.Add("extras/config-contexts", O{"name": "config", "data": want})
	dst.Add("extras/config-contexts", O{"name": "config", "data": map[string]any{"id": "old", "servers": []any{"secondary", "primary"}}})
	apply(t, sc, dc)
	got, err := json.Marshal(dst.Objects("extras/config-contexts")[0]["data"])
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"id":"new","servers":["primary","secondary"],"url":"https://example.com/api/dcim/sites/42/"}` {
		t.Fatalf("data = %s", got)
	}
	requireConverged(t, sc, dc)
}

func TestPreviewApplyDuplicateKeys(t *testing.T) {
	src, dst, sc, dc := pair(t)
	src.Add("dcim/sites", O{"name": "duplicate", "slug": "s1"})
	preview := planAfter(t, sc, dc)
	applied := apply(t, sc, dc)
	for _, p := range []*netbox.Plan{preview, applied} {
		for _, c := range p.Changes {
			if c.Endpoint == "dcim/sites" && c.Action != netbox.ActionAmbiguous {
				t.Errorf("duplicate decision = %+v", c)
			}
		}
	}
	if len(dst.Objects("dcim/sites")) != 0 {
		t.Fatal("ambiguous sites were written")
	}
}

func TestModuleBayDecisionsMatchPreview(t *testing.T) {
	for _, mode := range []string{"duplicate source", "duplicate destination", "moved between modules"} {
		t.Run(mode, func(t *testing.T) {
			src, dst, sc, dc := pair(t)
			dev := src.Objects("dcim/devices")[0]
			mfr := src.Objects("dcim/manufacturers")[0]
			mt := src.Add("dcim/module-types", O{"model": "carrier", "manufacturer": ref(mfr)})
			var mods []O
			for _, name := range []string{"one", "two"} {
				bay := src.Add("dcim/module-bays", O{"name": name, "device": ref(dev)})
				mods = append(mods, src.Add("dcim/modules", O{"device": ref(dev), "module_bay": ref(bay), "module_type": ref(mt), "status": choice("active")}))
			}
			sub := src.Add("dcim/module-bays", O{"name": "sub", "device": ref(dev), "module": ref(mods[0])})
			apply(t, sc, dc)
			switch mode {
			case "duplicate source":
				src.Add("dcim/module-bays", O{"name": "sub", "device": ref(dev), "module": ref(mods[0])})
			case "duplicate destination":
				for _, b := range dst.Objects("dcim/module-bays") {
					if b["name"] == "sub" {
						dst.Add("dcim/module-bays", O{"name": "sub", "device": b["device"], "module": b["module"]})
						break
					}
				}
				sub["description"] = "updated"
			default:
				sub["module"] = ref(mods[1])
			}
			preview := planAfter(t, sc, dc)
			applied := apply(t, sc, dc)
			for _, p := range []*netbox.Plan{preview, applied} {
				for _, c := range p.Changes {
					if c.Endpoint == "dcim/module-bays" && strings.HasSuffix(c.Object, " / sub") {
						if mode != "moved between modules" && c.Action != netbox.ActionAmbiguous {
							t.Errorf("%s: %+v", mode, c)
						}
						if mode == "moved between modules" && c.Action != netbox.ActionCreate && c.Action != netbox.ActionCreated {
							t.Errorf("move: %+v", c)
						}
					}
				}
			}
			if mode == "moved between modules" && len(dst.Objects("dcim/module-bays")) != 4 {
				t.Fatal("bay in the other module was adopted")
			}
		})
	}
}

func TestApplyRemapsCustomFieldDefaults(t *testing.T) {
	for _, multi := range []bool{false, true} {
		t.Run(fmt.Sprint(multi), func(t *testing.T) {
			src, dst, sc, dc := pair(t)
			site := src.Objects("dcim/sites")[0]
			dst.Add("dcim/sites", O{"name": "destination-only", "slug": "destination-only"})
			typ := "object"
			value := site["id"]
			if multi {
				typ = "multiobject"
				value = []any{site["id"]}
			}
			src.Add("extras/custom-fields", O{"name": "preferred_site", "type": choice(typ), "related_object_type": "dcim.site", "default": value})
			apply(t, sc, dc)
			var want any
			for _, o := range dst.Objects("dcim/sites") {
				if o["slug"] == "s1" {
					want = o["id"]
				}
			}
			if multi {
				want = []any{want}
			}
			for _, o := range dst.Objects("extras/custom-fields") {
				if o["name"] == "preferred_site" {
					got, _ := json.Marshal(o["default"])
					expected, _ := json.Marshal(want)
					if string(got) != string(expected) {
						t.Fatalf("default=%s want=%s", got, expected)
					}
				}
			}
			requireConverged(t, sc, dc)
		})
	}
}

func TestCancellationDuringFinalWritePropagates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			cancel()
			return
		}
		if strings.HasSuffix(r.URL.Path, "/1/") {
			w.Header().Set("ETag", `W/"old"`)
			_, _ = w.Write([]byte(`{"id":1,"name":"context","data":{"v":"old"},"last_updated":"old"}`))
			return
		}
		_, _ = w.Write([]byte(`{"count":1,"next":null,"results":[{"id":1,"name":"context","data":{"v":"old"},"last_updated":"old"}]}`))
	}))
	defer server.Close()
	reg, err := netbox.NewRegistry("4.3")
	if err != nil {
		t.Fatal(err)
	}
	model := reg.Model("extras/config-contexts")
	model.Deferred["data"] = true
	reg.Models = []*netbox.Model{model}
	c, err := netbox.New(netbox.Config{URL: server.URL, Token: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = netbox.Apply(ctx, reg, c, c, "4.3.5", "4.6.0", netbox.Snapshot{"extras/config-contexts": {O{"id": json.Number("2"), "name": "context", "data": map[string]any{"v": "new"}}}}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("final-write cancellation = %v", err)
	}
}

func TestApplyReplacesChangedMediaContent(t *testing.T) {
	for _, ep := range []string{"dcim/device-types", "extras/image-attachments"} {
		t.Run(ep, func(t *testing.T) {
			src, dst, sc, dc := pair(t)
			u := src.URL + "/media/content.png"
			src.AddFile("/media/content.png", []byte("old"))
			if ep == "dcim/device-types" {
				src.Objects(ep)[0]["front_image"] = u
			} else {
				site := src.Objects("dcim/sites")[0]
				src.Add(ep, O{"name": "photo", "object_type": "dcim.site", "object_id": site["id"], "image": u})
			}
			apply(t, sc, dc)
			src.AddFile("/media/content.png", []byte("new"))
			for _, o := range src.Objects(ep) {
				o["description"] = "updated metadata"
			}
			p := planAfter(t, sc, dc)
			found := false
			for _, c := range p.Changes {
				if c.Endpoint == ep && c.Action == netbox.ActionUpdate {
					found = true
				}
			}
			if !found {
				t.Fatal("changed media not planned")
			}
			apply(t, sc, dc)
			requireConverged(t, sc, dc)
			field := "image"
			if ep == "dcim/device-types" {
				field = "front_image"
			}
			for _, obj := range dst.Objects(ep) {
				if ep != "extras/image-attachments" || obj["name"] == "photo" {
					u, _ = obj[field].(string)
					break
				}
			}
			data, err := dc.Download(context.Background(), u)
			if err != nil || string(data) != "new" {
				t.Fatalf("content %q: %v", data, err)
			}
		})
	}
}

func TestApplyConcurrentDestinationChange(t *testing.T) {
	src, dst := netboxtest.New(t, "4.3.5"), netboxtest.New(t, "4.6.0")
	src.Add("dcim/sites", O{"name": "site", "slug": "site", "description": "source"})
	dest := dst.Add("dcim/sites", O{"name": "site", "slug": "site", "description": "original"})
	patches := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			patches++
			dest["description"] = "concurrent"
			if r.Header.Get("If-Match") != "" {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
		}
		u, _ := url.Parse(dst.URL)
		httputil.NewSingleHostReverseProxy(u).ServeHTTP(w, r)
	}))
	defer proxy.Close()
	sc, dc := client(t, src.URL, src.Token), client(t, proxy.URL, dst.Token)
	plan := apply(t, sc, dc)
	if plan.Failed() != 1 {
		t.Errorf("failed objects %d; want 1", plan.Failed())
	}
	if patches != 1 {
		t.Errorf("patch attempts %d; want 1", patches)
	}
	if dest["description"] != "concurrent" {
		t.Errorf("concurrent destination overwritten: %v", dest["description"])
	}
}

func TestApplyRefusesMissingConcurrencyProtection(t *testing.T) {
	for _, mode := range []string{"missing-etag", "changed-before-get"} {
		t.Run(mode, func(t *testing.T) {
			src, dst := netboxtest.New(t, "4.3.5"), netboxtest.New(t, "4.6.0")
			src.Add("dcim/sites", O{"name": "site", "slug": "site", "description": "source"})
			dest := dst.Add("dcim/sites", O{"name": "site", "slug": "site", "description": "original"})
			patches := 0
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					patches++
				}
				u, _ := url.Parse(dst.URL)
				proxy := httputil.NewSingleHostReverseProxy(u)
				if mode == "missing-etag" {
					proxy.ModifyResponse = func(resp *http.Response) error { resp.Header.Del("ETag"); return nil }
				}
				if mode == "changed-before-get" && strings.HasSuffix(r.URL.Path, "/1/") {
					dest["last_updated"] = "concurrent"
				}
				proxy.ServeHTTP(w, r)
			}))
			defer proxy.Close()
			plan := apply(t, client(t, src.URL, src.Token), client(t, proxy.URL, dst.Token))
			if plan.Failed() != 1 || patches != 0 || dest["description"] != "original" {
				t.Fatalf("failed=%d patches=%d description=%v", plan.Failed(), patches, dest["description"])
			}
		})
	}
}

func TestApplyMediaConflictAfterMetadataWrite(t *testing.T) {
	src, dst, sc, dc := pair(t)
	source := src.Objects("dcim/device-types")[0]
	source["front_image"] = src.URL + "/media/concurrent.png"
	src.AddFile("/media/concurrent.png", []byte("old"))
	apply(t, sc, dc)
	source["description"] = "metadata update"
	src.AddFile("/media/concurrent.png", []byte("new"))
	destination := dst.Objects("dcim/device-types")[0]
	uploads := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			uploads++
			destination["description"] = "concurrent"
			destination["last_updated"] = "concurrent"
		}
		u, _ := url.Parse(dst.URL)
		httputil.NewSingleHostReverseProxy(u).ServeHTTP(w, r)
	}))
	defer proxy.Close()
	destination["front_image"] = strings.ReplaceAll(destination["front_image"].(string), dst.URL, proxy.URL)
	plan := apply(t, sc, client(t, proxy.URL, dst.Token))
	if plan.Failed() != 1 || uploads != 1 {
		t.Fatalf("failures=%d uploads=%d", plan.Failed(), uploads)
	}
	if destination["description"] != "concurrent" {
		t.Fatalf("concurrent description overwritten: %v", destination["description"])
	}
	data, err := client(t, proxy.URL, dst.Token).Download(context.Background(), destination["front_image"].(string))
	if err != nil || string(data) != "old" {
		t.Fatalf("media changed despite conflict: %q %v", data, err)
	}
}

func TestApplyDetectsChangesBetweenPasses(t *testing.T) {
	for _, mode := range []string{"edit", "delete"} {
		t.Run(mode, func(t *testing.T) {
			src, dst := netboxtest.New(t, "4.3.5"), netboxtest.New(t, "4.6.0")
			src.Add("dcim/sites", O{"name": "site", "slug": "site", "description": "source"})
			dest := dst.Add("dcim/sites", O{"name": "site", "slug": "site", "description": "original"})
			u, _ := url.Parse(dst.URL)
			backend := httputil.NewSingleHostReverseProxy(u)
			reads, writes := 0, 0
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPatch {
					writes++
				}
				if r.URL.Path == "/api/dcim/sites/" {
					reads++
					if reads == 2 {
						if mode == "delete" {
							_, _ = w.Write([]byte(`{"count":0,"results":[]}`))
							return
						}
						dest["last_updated"] = "newer"
						dest["description"] = "operator"
					}
				}
				backend.ServeHTTP(w, r)
			}))
			defer proxy.Close()
			p := apply(t, client(t, src.URL, src.Token), client(t, proxy.URL, dst.Token))
			if p.Failed() != 1 || writes != 1 {
				t.Fatalf("failures=%d writes=%d", p.Failed(), writes)
			}
		})
	}
}

func TestApplyRefusesLegacyDestinationBeforeWrites(t *testing.T) {
	reg, _ := netbox.NewRegistry("4.3")
	if _, err := netbox.Apply(t.Context(), reg, nil, nil, "4.3.5", "4.3.5", nil, nil); err == nil || !strings.Contains(err.Error(), "ETag") {
		t.Fatalf("expected early refusal: %v", err)
	}
}

func TestAmbiguousContactPreventsAssignmentUpdate(t *testing.T) {
	src, dst := netboxtest.New(t, "4.3.5"), netboxtest.New(t, "4.6.0")
	add := func(s *netboxtest.Server, priority string) O {
		site := s.Add("dcim/sites", O{"name": "site", "slug": "site"})
		contact := s.Add("tenancy/contacts", O{"name": "duplicate"})
		return s.Add("tenancy/contact-assignments", O{"object_type": "dcim.site", "object_id": site["id"], "contact": ref(contact), "priority": choice(priority)})
	}
	add(src, "primary")
	assignment := add(dst, "secondary")
	dst.Add("tenancy/contacts", O{"name": "duplicate"})
	sc, dc := client(t, src.URL, src.Token), client(t, dst.URL, dst.Token)
	for _, p := range []*netbox.Plan{planAfter(t, sc, dc), apply(t, sc, dc)} {
		found := false
		for _, c := range p.Changes {
			if c.Endpoint == "tenancy/contact-assignments" && c.Action == netbox.ActionUnresolved {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected unresolved assignment: %+v", p.Changes)
		}
	}
	if fmt.Sprint(assignment["priority"]) != fmt.Sprint(choice("secondary")) {
		t.Fatal("assignment changed")
	}
}
