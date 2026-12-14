package netbox

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// side builds one instance's snapshot with IDs and URLs as NetBox gives them;
// offset makes the two sides' IDs differ, so a match by ID would fail.
type side struct {
	snap   Snapshot
	offset int
}

func (s *side) add(ep string, o Object) Object {
	id := s.offset + len(s.snap[ep]) + 1
	o["id"] = json.Number(fmt.Sprint(id))
	o["url"] = fmt.Sprintf("https://nb.example.com/api/%s/%d/", ep, id)
	if _, ok := o["display"]; !ok {
		o["display"] = fmt.Sprint(o["name"])
	}
	s.snap[ep] = append(s.snap[ep], o)
	return o
}

func ref(o Object) map[string]any {
	return map[string]any{"id": o["id"], "url": o["url"], "display": o["display"]}
}

func choice(v string) map[string]any { return map[string]any{"value": v, "label": strings.ToUpper(v)} }

// region builds the same small region on a side: a site, a device with an
// interface from its type's template, and an IP on that interface.
func region(offset int, mtu string) *side {
	s := &side{snap: Snapshot{}, offset: offset}
	s.add("extras/custom-fields", Object{"name": "owner", "type": choice("object"), "related_object_type": "tenancy.tenant"})
	site := s.add("dcim/sites", Object{"name": "Site 1", "slug": "site-1", "status": choice("active")})
	mfr := s.add("dcim/manufacturers", Object{"name": "Acme", "slug": "acme"})
	dt := s.add("dcim/device-types", Object{"model": "S1", "slug": "s1", "manufacturer": ref(mfr), "display": "S1"})
	s.add("dcim/interface-templates", Object{"name": "eth0", "device_type": ref(dt)})
	role := s.add("dcim/device-roles", Object{"name": "Compute", "slug": "compute"})
	tenant := s.add("tenancy/tenants", Object{"name": "T", "slug": "t"})
	dev := s.add("dcim/devices", Object{"name": "node-1", "site": ref(site), "tenant": nil, "device_type": ref(dt),
		"role": ref(role), "status": choice("active"),
		"custom_fields": map[string]any{"owner": ref(tenant), "state": nil}})
	iface := s.add("dcim/interfaces", Object{"name": "eth0", "device": ref(dev), "type": choice("1000base-t"),
		"mtu": json.Number(mtu), "enabled": true, "tags": []any{}})
	s.add("ipam/ip-addresses", Object{"address": "192.0.2.10/24", "vrf": nil, "status": choice("active"),
		"assigned_object_type": "dcim.interface", "assigned_object_id": iface["id"], "display": "192.0.2.10/24"})
	return s
}

func plan(t *testing.T, srcV, dstV string, src, dst Snapshot) *Plan {
	t.Helper()
	reg, err := NewRegistry(majorMinor(srcV))
	if err != nil {
		t.Fatal(err)
	}
	p, err := BuildPlan(reg, srcV, dstV, src, dst, map[string]int{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func actions(p *Plan) map[string]Change {
	out := map[string]Change{}
	for _, c := range p.Changes {
		out[c.Endpoint+" "+c.Object] = c
	}
	return out
}

func TestPlanMatchesByNaturalKey(t *testing.T) {
	p := plan(t, "4.3.5", "4.3.7", region(0, "1500").snap, region(100, "1500").snap)
	for _, c := range p.Changes {
		if c.Action != ActionSame {
			t.Errorf("%s %s: %s %s; want up to date", c.Endpoint, c.Object, c.Action, c.Detail)
		}
	}
}

func TestPlanCreateAndUpdate(t *testing.T) {
	dst := region(100, "9000")
	dst.add("dcim/sites", Object{"name": "B only", "slug": "b-only"})
	delete(dst.snap, "ipam/ip-addresses")
	got := actions(plan(t, "4.3.5", "4.3.5", region(0, "1500").snap, dst.snap))

	if c := got["dcim/interfaces node-1 / eth0"]; c.Action != ActionUpdate || c.Detail != "mtu" {
		t.Errorf("interface: %+v; want update of mtu", c)
	}
	if c := got["ipam/ip-addresses 192.0.2.10/24"]; c.Action != ActionCreate {
		t.Errorf("ip address: %+v; want create", c)
	}
	p := plan(t, "4.3.5", "4.3.5", region(0, "1500").snap, dst.snap)
	for _, s := range p.Summaries {
		if s.Endpoint == "dcim/sites" && s.DestinationOnly != 1 {
			t.Errorf("sites: destination only %d; want 1", s.DestinationOnly)
		}
	}
}

func TestPlanCustomFieldReference(t *testing.T) {
	src := region(0, "1500")
	other := src.add("tenancy/tenants", Object{"name": "Other", "slug": "other"})
	src.snap["dcim/devices"][0]["custom_fields"].(map[string]any)["owner"] = ref(other)
	dst := region(100, "1500")
	dst.add("tenancy/tenants", Object{"name": "Other", "slug": "other"})
	c := actions(plan(t, "4.3.5", "4.3.5", src.snap, dst.snap))["dcim/devices node-1"]
	if c.Action != ActionUpdate || c.Detail != "custom_fields.owner" {
		t.Errorf("device: %+v; want update of custom_fields.owner", c)
	}
}

func TestPlanUnmatched(t *testing.T) {
	src := region(0, "1500")
	src.add("dcim/devices", Object{"name": nil, "display": "Unnamed device", "site": ref(src.snap["dcim/sites"][0])})
	dst := region(100, "1500")
	dst.add("dcim/sites", Object{"name": "Site 1 copy", "slug": "site-1"})
	got := actions(plan(t, "4.3.5", "4.3.5", src.snap, dst.snap))
	if c := got["dcim/devices Unnamed device"]; c.Action != ActionNoKey {
		t.Errorf("unnamed device: %+v; want no key", c)
	}
	if c := got["dcim/sites Site 1"]; c.Action != ActionAmbiguous {
		t.Errorf("site: %+v; want ambiguous", c)
	}
}

func TestPlanFromTemplate(t *testing.T) {
	dst := region(100, "1500")
	delete(dst.snap, "dcim/devices")
	delete(dst.snap, "dcim/interfaces")
	c := actions(plan(t, "4.3.5", "4.3.5", region(0, "1500").snap, dst.snap))["dcim/interfaces node-1 / eth0"]
	if c.Action != ActionCreate || !strings.Contains(c.Detail, "template") {
		t.Errorf("interface: %+v; want create from the template", c)
	}
}

// NetBox 4.5 turned a front port's rear_port/rear_port_position into rear_ports.
func TestPlanFrontPortRule(t *testing.T) {
	build := func(offset int, v46 bool, pos string) *side {
		s := region(offset, "1500")
		dev := s.snap["dcim/devices"][0]
		rp := s.add("dcim/rear-ports", Object{"name": "R1", "device": ref(dev), "positions": json.Number("4")})
		fp := Object{"name": "F1", "device": ref(dev)}
		if v46 {
			fp["positions"] = json.Number("1")
			fp["rear_ports"] = []any{map[string]any{"position": json.Number("1"), "rear_port": rp["id"], "rear_port_position": json.Number(pos)}}
		} else {
			fp["rear_port"] = ref(rp)
			fp["rear_port_position"] = json.Number(pos)
		}
		s.add("dcim/front-ports", fp)
		return s
	}
	same := actions(plan(t, "4.6.0", "4.6.0", build(0, true, "2").snap, build(100, true, "2").snap))
	if c := same["dcim/front-ports node-1 / F1"]; c.Action != ActionSame {
		t.Errorf("modern front port: %+v", c)
	}
	got := actions(plan(t, "4.3.5", "4.6.0", build(0, false, "2").snap, build(100, true, "2").snap))
	if c := got["dcim/front-ports node-1 / F1"]; c.Action != ActionSame {
		t.Errorf("front port: %+v; want up to date", c)
	}
	got = actions(plan(t, "4.3.5", "4.6.0", build(0, false, "2").snap, build(100, true, "3").snap))
	if c := got["dcim/front-ports node-1 / F1"]; c.Action != ActionUpdate || c.Detail != "rear_ports" {
		t.Errorf("front port: %+v; want update of rear_ports", c)
	}
}

func TestCheckVersions(t *testing.T) {
	for _, tc := range []struct {
		src, dst string
		ok       bool
	}{
		{"4.3.5", "4.3.5", true},
		{"4.3.5", "4.6.0", true},
		{"4.3.5", "4.5.2", false},
		{"4.6.0", "4.3.5", false},
		{"4.6.0", "4.6.0", true},
		{"4.6.2", "4.6.0", true},
		{"4.7.0", "4.6.0", true},
		{"4.3.5", "4.7.0", true},
		{"4.6.0", "4.7.0", true},
		{"4.2.9", "4.3.5", false},
	} {
		if err := CheckVersions(tc.src, tc.dst); (err == nil) != tc.ok {
			t.Errorf("CheckVersions(%s, %s) = %v; want ok=%t", tc.src, tc.dst, err, tc.ok)
		}
	}
}
