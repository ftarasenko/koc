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
