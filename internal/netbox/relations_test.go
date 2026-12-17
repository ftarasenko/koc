package netbox

import (
	"encoding/json"
	"strings"
	"testing"
)

// richRegion holds every kind of relation the registry carries, each target
// endpoint with at least two objects so a relation can be pointed elsewhere.
func richRegion() Snapshot {
	s := &side{snap: Snapshot{}}
	s.add("extras/custom-fields", Object{"name": "owner", "type": choice("object"), "related_object_type": "tenancy.tenant"})
	tagA := s.add("extras/tags", Object{"name": "a", "slug": "a"})
	s.add("extras/tags", Object{"name": "b", "slug": "b"})
	rg := s.add("dcim/regions", Object{"name": "R1", "slug": "r1", "parent": nil})
	s.add("dcim/regions", Object{"name": "R2", "slug": "r2", "parent": ref(rg)})
	tn := s.add("tenancy/tenants", Object{"name": "T1", "slug": "t1"})
	s.add("tenancy/tenants", Object{"name": "T2", "slug": "t2"})
	site := s.add("dcim/sites", Object{"name": "S1", "slug": "s1", "region": ref(rg), "tenant": ref(tn), "tags": []any{ref(tagA)}})
	site2 := s.add("dcim/sites", Object{"name": "S2", "slug": "s2"})
	mfr := s.add("dcim/manufacturers", Object{"name": "M", "slug": "m"})
	s.add("dcim/manufacturers", Object{"name": "M2", "slug": "m2"})
	dt := s.add("dcim/device-types", Object{"model": "DT", "slug": "dt", "manufacturer": ref(mfr), "display": "DT"})
	s.add("dcim/device-types", Object{"model": "DT2", "slug": "dt2", "manufacturer": ref(mfr), "display": "DT2"})
	role := s.add("dcim/device-roles", Object{"name": "Role", "slug": "role"})
	s.add("dcim/device-roles", Object{"name": "Role2", "slug": "role2"})
	vc := s.add("dcim/virtual-chassis", Object{"name": "VC1"})
	s.add("dcim/virtual-chassis", Object{"name": "VC2"})
	vrf := s.add("ipam/vrfs", Object{"name": "V1", "rd": nil})
	s.add("ipam/vrfs", Object{"name": "V2", "rd": nil})
	vlan := s.add("ipam/vlans", Object{"name": "VL10", "vid": json.Number("10"), "site": ref(site), "group": nil})
	vlan2 := s.add("ipam/vlans", Object{"name": "VL20", "vid": json.Number("20"), "site": ref(site), "group": nil})
	s.add("ipam/prefixes", Object{"prefix": "192.0.2.0/24", "vrf": ref(vrf), "vlan": ref(vlan),
		"scope_type": "dcim.site", "scope_id": site["id"], "display": "192.0.2.0/24"})

	var devs []Object
	for i, name := range []string{"d1", "d2"} {
		devs = append(devs, s.add("dcim/devices", Object{"name": name, "site": ref(site), "tenant": ref(tn),
			"device_type": ref(dt), "role": ref(role), "virtual_chassis": ref(vc), "vc_position": json.Number([]string{"1", "2"}[i]),
			"custom_fields": map[string]any{"owner": ref(tn)}}))
	}
	var ifs []Object
	for _, d := range devs {
		lag := s.add("dcim/interfaces", Object{"name": "bond0", "device": ref(d), "type": choice("lag")})
		ifs = append(ifs, lag, s.add("dcim/interfaces", Object{"name": "eth0", "device": ref(d), "lag": ref(lag),
			"untagged_vlan": ref(vlan), "tagged_vlans": []any{ref(vlan2)}, "vrf": ref(vrf)}))
	}
	ip := s.add("ipam/ip-addresses", Object{"address": "192.0.2.1/24", "vrf": ref(vrf), "display": "192.0.2.1/24",
		"assigned_object_type": "dcim.interface", "assigned_object_id": ifs[1]["id"]})
	s.add("ipam/ip-addresses", Object{"address": "192.0.2.2/24", "vrf": ref(vrf), "display": "192.0.2.2/24",
		"assigned_object_type": "dcim.interface", "assigned_object_id": ifs[3]["id"]})
	devs[0]["primary_ip4"] = ref(ip)
	vc["master"] = ref(devs[0])
	s.add("dcim/mac-addresses", Object{"mac_address": "02:00:00:00:00:01", "display": "02:00:00:00:00:01",
		"assigned_object_type": "dcim.interface", "assigned_object_id": ifs[1]["id"]})
	s.add("dcim/cables", Object{"label": "c1", "display": "c1",
		"a_terminations": []any{map[string]any{"object_type": "dcim.interface", "object_id": ifs[1]["id"]}},
		"b_terminations": []any{map[string]any{"object_type": "dcim.interface", "object_id": ifs[3]["id"]}}})
	s.add("extras/config-contexts", Object{"name": "cc", "weight": json.Number("100"), "sites": []any{ref(site), ref(site2)}})
	s.add("extras/journal-entries", Object{"kind": choice("info"), "comments": "note", "display": "note",
		"assigned_object_type": "dcim.device", "assigned_object_id": devs[0]["id"]})
	return s.snap
}

func changesOf(p *Plan, ep string) []Change {
	var out []Change
	for _, c := range p.Changes {
		if c.Endpoint == ep {
			out = append(out, c)
		}
	}
	return out
}

// Pointing any one relation elsewhere must change the plan for its object:
// a relation the comparison ignored would be silently left as it is on the destination.
func TestPlanDetectsEveryRelationChange(t *testing.T) {
	reg, err := NewRegistry("4.3")
	if err != nil {
		t.Fatal(err)
	}
	base := richRegion()
	if p := plan(t, "4.3.5", "4.3.5", base, base); len(p.Changes) == 0 {
		t.Fatal("empty plan")
	} else {
		for _, c := range p.Changes {
			if c.Action != ActionSame {
				t.Fatalf("unchanged region: %+v", c)
			}
		}
	}
	tried := map[fieldKind]int{}
	cfTried := 0
	for _, m := range reg.Models {
		for i := range base[m.Endpoint] {
			for _, f := range m.Fields {
				mut := cloneSnapshot(base)
				if !mutate(reg, base, f, mut[m.Endpoint][i]) {
					continue
				}
				tried[f.Kind]++
				if f.Name == "custom_fields" {
					cfTried++
				}
				c := changesOf(plan(t, "4.3.5", "4.3.5", mut, base), m.Endpoint)[i]
				if c.Action == ActionSame {
					t.Errorf("%s %s: changing %s went unnoticed", m.Endpoint, c.Object, f.Name)
				}
			}
		}
	}
	for _, k := range []fieldKind{kindRef, kindRefList, kindGeneric, kindGenericList} {
		if tried[k] == 0 {
			t.Errorf("no relation of kind %d was exercised", k)
		}
	}
	if cfTried == 0 {
		t.Error("no custom field reference was exercised")
	}
	t.Logf("relations changed by kind: %v, custom fields %d", tried, cfTried)
}

func TestPlanUnresolvedReferences(t *testing.T) {
	src := richRegion()
	src["dcim/devices"][1]["name"] = nil
	(&side{snap: src, offset: 50}).add("extras/journal-entries", Object{"kind": choice("info"), "comments": "by user",
		"display": "by user", "assigned_object_type": "users.user", "assigned_object_id": json.Number("1")})
	p := plan(t, "4.3.5", "4.3.5", src, richRegion())

	want := map[string]string{
		"dcim/devices":           "",
		"dcim/interfaces":        "d2",
		"ipam/ip-addresses":      "192.0.2.2/24",
		"dcim/cables":            "c1",
		"extras/journal-entries": "by user",
	}
	for ep, obj := range want {
		found := false
		for _, c := range changesOf(p, ep) {
			if (obj == "" && c.Action == ActionNoKey) || (obj != "" && strings.Contains(c.Object, obj) && c.Action == ActionUnresolved) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no unresolved %q in %+v", ep, obj, changesOf(p, ep))
		}
	}
	for _, c := range changesOf(p, "extras/journal-entries") {
		if c.Object == "by user" && !strings.Contains(c.Detail, "not moved") {
			t.Errorf("journal entry on a user: %q", c.Detail)
		}
	}
	for _, c := range changesOf(p, "dcim/interfaces") {
		if strings.HasPrefix(c.Object, "d1") && c.Action != ActionSame {
			t.Errorf("%s: %s; the named device's interfaces are unaffected", c.Object, c.Action)
		}
	}
	for _, s := range p.Summaries {
		if s.Endpoint == "ipam/ip-addresses" && s.Unmatched != 1 {
			t.Errorf("ip addresses unmatched %d; want 1", s.Unmatched)
		}
	}
}

func TestPlanMissingTarget(t *testing.T) {
	src := richRegion()
	src["dcim/interfaces"][1]["vrf"] = map[string]any{"id": json.Number("99"), "url": "https://nb.example.com/api/ipam/vrfs/99/"}
	c := changesOf(plan(t, "4.3.5", "4.3.5", src, richRegion()), "dcim/interfaces")[1]
	if c.Action != ActionUnresolved || !strings.Contains(c.Detail, "missing") {
		t.Errorf("interface with a dangling vrf: %+v", c)
	}
}

// A compared field that points at an endpoint koc does not move could never be written.
func TestNoComparedFieldTargetsSkippedModel(t *testing.T) {
	for _, v := range []string{"4.3", "4.6"} {
		t.Run(v, func(t *testing.T) { noFieldTargetsSkipped(t, v) })
	}
}

func noFieldTargetsSkipped(t *testing.T, version string) {
	reg, err := NewRegistry(version)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range reg.Models {
		if m.Skip != "" {
			continue
		}
		for _, f := range m.Fields {
			if f.Kind != kindRef && f.Kind != kindRefList {
				continue
			}
			tm := reg.Model(f.Target)
			if tm == nil {
				t.Errorf("%s.%s: unknown target %s", m.Endpoint, f.Name, f.Target)
			} else if tm.Skip != "" {
				t.Errorf("%s.%s points at %s, which is not moved", m.Endpoint, f.Name, f.Target)
			}
		}
	}
}

func otherOf(base Snapshot, ep, cur string) Object {
	for _, c := range base[ep] {
		if idString(c["id"]) != cur {
			return c
		}
	}
	return nil
}

func nested(o Object) map[string]any { return map[string]any{"id": o["id"], "url": o["url"]} }

// mutate points one relation of o at another object; false when o has none to change.
func mutate(reg *Registry, base Snapshot, f Field, o Object) bool {
	switch f.Kind {
	case kindRef:
		if r, ok := o[f.Name].(map[string]any); ok {
			if other := otherOf(base, f.Target, idString(r["id"])); other != nil {
				o[f.Name] = nested(other)
				return true
			}
		}
	case kindRefList:
		if list, _ := o[f.Name].([]any); len(list) > 0 {
			o[f.Name] = list[1:]
			return true
		}
	case kindGeneric:
		ct, _ := o[f.Name+"_type"].(string)
		if m := reg.ByContentType(ct); m != nil {
			if other := otherOf(base, m.Endpoint, idString(o[f.Name+"_id"])); other != nil {
				o[f.Name+"_id"] = other["id"]
				return true
			}
		}
	case kindGenericList:
		if list, _ := o[f.Name].([]any); len(list) > 0 {
			term, _ := list[0].(map[string]any)
			ct, _ := term["object_type"].(string)
			if m := reg.ByContentType(ct); m != nil {
				if other := otherOf(base, m.Endpoint, idString(term["object_id"])); other != nil {
					term["object_id"] = other["id"]
					return true
				}
			}
		}
	case kindCustom:
		return f.Name == "custom_fields" && mutateCustomField(base, o)
	}
	return false
}

func mutateCustomField(base Snapshot, o Object) bool {
	cf, _ := o["custom_fields"].(map[string]any)
	for k, v := range cf {
		if r, ok := v.(map[string]any); ok {
			u, _ := r["url"].(string)
			if other := otherOf(base, endpointOf(u), idString(r["id"])); other != nil {
				cf[k] = nested(other)
				return true
			}
		}
	}
	return false
}
