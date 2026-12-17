package netbox

import (
	"fmt"
	"strings"
)

type modelMatcher struct {
	p            *planner
	model        *Model
	destination  []Object
	byKey        map[string][]Object
	sourceCounts map[string]int
	sourceKeys   map[string]bool
	taken        map[string]bool
}

type decision struct {
	Change
	Key         string
	Destination Object
}

func (p *planner) matcher(m *Model, src, dst []Object) *modelMatcher {
	x := &modelMatcher{p: p, model: m, destination: dst, byKey: map[string][]Object{}, sourceCounts: map[string]int{}, sourceKeys: map[string]bool{}, taken: map[string]bool{}}
	for _, o := range dst {
		if k, ok := p.dst.key(m, o); ok {
			x.byKey[k] = append(x.byKey[k], o)
		}
	}
	if m.Endpoint == "ipam/ip-addresses" {
		x.matchUnassignedIPs(src, dst)
	}
	for _, o := range src {
		if k, ok := p.src.key(m, o); ok {
			x.sourceCounts[k]++
			x.sourceKeys[k] = true
			if len(x.byKey[k]) > 1 {
				p.unresolved[m.Endpoint+"#"+idString(o["id"])] = "ambiguous destination"
			}
		}
	}
	return x
}

func (x *modelMatcher) matchUnassignedIPs(src, dst []Object) {
	scope := *x.model
	scope.Key = []string{"vrf", "!address", "tenant"}
	count := map[string]int{}
	for _, o := range src {
		if k, ok := x.p.src.key(&scope, o); ok {
			count[k]++
		}
	}
	available, claimed := x.unassignedPool(&scope, src, dst)
	for _, o := range src {
		if isEmpty(o["assigned_object_type"]) || isEmpty(o["assigned_object_id"]) {
			continue
		}
		full, ok := x.p.src.key(x.model, o)
		if !ok || len(x.byKey[full]) != 0 {
			continue
		}
		key, _ := x.p.src.key(&scope, o)
		id := x.model.Endpoint + "#" + idString(o["id"])
		switch {
		case count[key] == 1 && len(available[key]) > 0:
			x.byKey[full] = available[key]
		case count[key] == 1 && claimed[key]:
			x.p.unresolved[id] = "its only candidate unassigned IP is matched to another source address"
		case count[key] > 1 && (len(available[key]) > 0 || claimed[key]):
			x.p.unresolved[id] = "multiple source addresses could claim the same unassigned IP"
		}
	}
}

// unassignedPool groups the unassigned destination IPs by the scope key. An
// IP that an exact match already took is claimed, not available.
func (x *modelMatcher) unassignedPool(scope *Model, src, dst []Object) (available map[string][]Object, claimed map[string]bool) {
	exact := map[string]bool{}
	for _, o := range src {
		if full, ok := x.p.src.key(x.model, o); ok {
			for _, d := range x.byKey[full] {
				exact[idString(d["id"])] = true
			}
		}
	}
	available, claimed = map[string][]Object{}, map[string]bool{}
	for _, o := range dst {
		if !isEmpty(o["assigned_object_type"]) || !isEmpty(o["assigned_object_id"]) {
			continue
		}
		k, ok := x.p.dst.key(scope, o)
		switch {
		case !ok:
		case exact[idString(o["id"])]:
			claimed[k] = true
		default:
			available[k] = append(available[k], o)
		}
	}
	return available, claimed
}

func (x *modelMatcher) decide(o Object, fields []Field) decision {
	m, p := x.model, x.p
	k, ok := p.src.key(m, o)
	d := decision{Change: Change{Endpoint: m.Endpoint, Object: describe(m.Endpoint, o)}, Key: k}
	switch {
	case !ok:
		d.Action, d.Detail = ActionNoKey, "a key field is empty: "+strings.Join(m.Key, ", ")
		return d
	case x.sourceCounts[k] > 1:
		d.Action, d.Detail = ActionAmbiguous, fmt.Sprintf("%d source objects share its key", x.sourceCounts[k])
		return d
	case len(x.byKey[k]) > 1:
		d.Action, d.Detail = ActionAmbiguous, fmt.Sprintf("%d destination objects share its key", len(x.byKey[k]))
		return d
	case p.unresolved[m.Endpoint+"#"+idString(o["id"])] != "":
		d.Action, d.Detail = ActionUnresolved, p.unresolved[m.Endpoint+"#"+idString(o["id"])]
		return d
	}
	if reason := p.unresolvedRef(fields, o); reason != "" {
		p.unresolved[m.Endpoint+"#"+idString(o["id"])] = reason
		d.Action, d.Detail = ActionUnresolved, reason
		return d
	}
	matches := x.byKey[k]

	switch len(matches) {
	case 0:
		d.Action = ActionCreate
	case 1:
		d.Destination = matches[0]
		if detail := uncheckedMedia(fields, o, matches[0]); detail != "" {
			d.Action, d.Detail = ActionUnchecked, detail
			return d
		}
		x.taken[idString(matches[0]["id"])] = true
		if fields := p.diff(fields, o, matches[0]); len(fields) > 0 {
			d.Action, d.Detail = ActionUpdate, strings.Join(fields, ", ")
		} else {
			d.Action = ActionSame
		}
	}
	return d
}

func (x *modelMatcher) added(key string, o Object) {
	x.byKey[key] = []Object{o}
	x.destination = append(x.destination, o)
}
