package netbox

import (
	"slices"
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
