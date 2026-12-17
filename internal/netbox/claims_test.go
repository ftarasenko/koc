package netbox

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

func ipChanges(p *Plan) []Change {
	var out []Change
	for _, c := range p.Changes {
		if c.Endpoint == "ipam/ip-addresses" {
			out = append(out, c)
		}
	}
	return out
}

// Two source addresses (same address and VRF, other tenants) must never be
// planned onto one destination object, whatever their order.
func TestUnassignedIPClaimedOnce(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		src, dst := region(0, "1500"), region(100, "1500")
		other := src.add("ipam/ip-addresses", Object{"address": "192.0.2.10/24", "vrf": nil, "status": choice("active"),
			"tenant": ref(src.snap["tenancy/tenants"][0]), "display": "192.0.2.10/24"})
		_ = other
		if reverse {
			slices.Reverse(src.snap["ipam/ip-addresses"])
		}
		ip := dst.snap["ipam/ip-addresses"][0]
		delete(ip, "assigned_object_type")
		delete(ip, "assigned_object_id")

		changes := ipChanges(plan(t, "4.3.5", "4.6.0", src.snap, dst.snap))
		if len(changes) != 2 {
			t.Fatalf("reverse=%v: %d changes: %+v", reverse, len(changes), changes)
		}
		var updates, unresolved int
		for _, c := range changes {
			switch c.Action {
			case ActionUpdate:
				updates++
			case ActionUnresolved, ActionAmbiguous:
				unresolved++
			}
		}
		if updates != 1 || unresolved != 1 {
			t.Fatalf("reverse=%v: want one update and one not written, got %+v", reverse, changes)
		}
	}
}

// Two destination candidates are ambiguous: nothing is written.
func TestUnassignedIPTwoCandidatesAmbiguous(t *testing.T) {
	src, dst := region(0, "1500"), region(100, "1500")
	for _, ip := range dst.snap["ipam/ip-addresses"] {
		delete(ip, "assigned_object_type")
		delete(ip, "assigned_object_id")
	}
	dst.add("ipam/ip-addresses", Object{"address": "192.0.2.10/24", "vrf": nil, "status": choice("active"), "display": "192.0.2.10/24"})
	changes := ipChanges(plan(t, "4.3.5", "4.6.0", src.snap, dst.snap))
	if len(changes) != 1 || changes[0].Action != ActionAmbiguous {
		t.Fatalf("got %+v", changes)
	}
}

func owners(s *side, members ...any) Object {
	user := s.add("users/users", Object{"username": "u", "display": "u"})
	group := s.add("users/owner-groups", Object{"name": "g"})
	o := Object{"name": "ops", "group": ref(group), "users": []any{}, "user_groups": []any{}}
	if len(members) > 0 {
		o["users"] = []any{ref(user)}
	}
	return s.add("users/owners", o)
}

func ownerChanges(p *Plan) []Change {
	var out []Change
	for _, c := range p.Changes {
		if c.Endpoint == "users/owners" {
			out = append(out, c)
		}
	}
	return out
}

// An owner's memberships are users and groups that are not moved: an empty
// source never clears the destination's, and a populated one is still placed.
func TestOwnerMembersAreNotCompared(t *testing.T) {
	src, dst := region(0, "1500"), region(100, "1500")
	owners(src)
	o := owners(dst, "member")
	if len(o["users"].([]any)) != 1 {
		t.Fatal("fixture")
	}
	for _, c := range ownerChanges(plan(t, "4.6.0", "4.6.0", src.snap, dst.snap)) {
		if c.Action != ActionSame {
			t.Fatalf("empty source members against a populated destination: %+v", c)
		}
	}
}

func TestPopulatedOwnerIsPlaced(t *testing.T) {
	src, dst := region(0, "1500"), region(100, "1500")
	o := owners(src, "member")
	src.snap["dcim/sites"][0]["owner"] = ref(o)
	p := plan(t, "4.6.0", "4.6.0", src.snap, dst.snap)
	for _, c := range ownerChanges(p) {
		if c.Action != ActionCreate {
			t.Fatalf("populated source owner: %+v", c)
		}
	}
	c := actions(p)["dcim/sites Site 1"]
	if c.Action == ActionUnresolved {
		t.Fatalf("site that refers to the owner is blocked: %+v", c)
	}
	for _, s := range p.Summaries {
		if s.Endpoint == "users/owners" && len(s.NotMoved) != 2 {
			t.Fatalf("owner members not listed as not moved: %+v", s)
		}
	}
}

func writeFailureFor(t *testing.T, endpoint, body string) string {
	t.Helper()
	reg, err := NewRegistry("4.6")
	if err != nil {
		t.Fatal(err)
	}
	m := reg.Model(endpoint)
	if m == nil {
		t.Fatalf("no model %s", endpoint)
	}
	return writeFailure(m, &APIError{Method: "POST", Path: "/api/" + endpoint + "/", Status: http.StatusBadRequest, Message: body})
}

// A rejected secret never reaches the report, however short and wherever the
// server echoes it: only the field names and the status are printed.
func TestWriteFailureNeverEchoesSecrets(t *testing.T) {
	const secret = "hunter2"
	cases := map[string]string{
		"wireless/wireless-lans":          `{"auth_psk":["Ensure this value has at least 8 characters: hunter2."]}`,
		"wireless/wireless-links":         `{"auth_psk":["hunter2 is not valid"],"non_field_errors":["Invalid key hunter2"]}`,
		"ipam/fhrp-groups":                `{"auth_key":["\"hunter2\" is too short"],"detail":["bad hunter2"]}`,
		"vpn/ike-policies":                `{"preshared_key":["hunter2"],"non_field_errors":["PSK hunter2 rejected"]}`,
		"dcim/devices":                    `{"non_field_errors":["Invalid data: hunter2"],"local_context_data":["hunter2"]}`,
		"virtualization/virtual-machines": `{"non_field_errors":["bad hunter2"]}`,
		"dcim/sites":                      `{"auth_psk":["hunter2"],"preshared_key":["hunter2"],"auth_key":["hunter2"]}`,
	}
	for ep, body := range cases {
		msg := writeFailureFor(t, ep, body)
		if strings.Contains(msg, secret) || strings.Contains(msg, "is not valid") || strings.Contains(msg, "non_field_errors:") {
			t.Errorf("%s leaks: %s", ep, msg)
		}
		if !strings.Contains(msg, "HTTP 400") {
			t.Errorf("%s lost the status: %s", ep, msg)
		}
	}
	if msg := writeFailureFor(t, "wireless/wireless-lans", `{"auth_psk":["x"],"ssid":["y"]}`); !strings.Contains(msg, "auth_psk") || !strings.Contains(msg, "ssid") {
		t.Errorf("field names missing: %s", msg)
	}
	if msg := writeFailureFor(t, "dcim/sites", `{"name":["site with this name already exists."]}`); !strings.Contains(msg, "name: site with this name already exists.") {
		t.Errorf("an ordinary endpoint lost its text: %s", msg)
	}
}
