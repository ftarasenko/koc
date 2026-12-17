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
