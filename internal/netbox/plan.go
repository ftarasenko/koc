package netbox

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Snapshot is every object of each endpoint, as one side's API returned them.
type Snapshot map[string][]Object

// Action is what applying the plan does with one source object.
type Action string

// Actions of a plan.
const (
	ActionCreate    Action = "create"
	ActionUpdate    Action = "update"
	ActionSame      Action = "up to date"
	ActionNoKey     Action = "no key"
	ActionAmbiguous Action = "ambiguous"
	// ActionUnresolved: a reference cannot be carried over, directly or through
	// what it points at, so the object cannot be placed on the destination.
	ActionUnresolved Action = "unresolved"
)

// Change is the plan for one source object.
type Change struct {
	Endpoint string
	Object   string // how the source shows it
	Action   Action
	Detail   string
}

// Summary counts one endpoint's plan.
type Summary struct {
	Endpoint                                string
	Source, Create, Update, Same, Unmatched int
	// FromTemplate counts the creates NetBox does itself with a new parent.
	FromTemplate int
	// Failed counts the objects an applied run could not write.
	Failed          int
	DestinationOnly int
	Skip            string
}

// Plan is the comparison of a source snapshot with the destination's.
type Plan struct {
	Changes   []Change
	Summaries []Summary
}

// rule adapts source objects of one endpoint to the destination version.
type rule struct {
	endpoint string
	// fields rewrites the compared field list.
	fields func([]Field) []Field
	// src rewrites a source object in place; dst rewrites a destination one.
	src, dst func(Object)
}

// rulesFor returns the rules from source to destination major.minor, or an
// error when the pair has not been verified.
func rulesFor(src, dst string) ([]rule, error) {
	if src == dst {
		return nil, nil
	}
	if src == "4.3" && dst == "4.6" {
		return []rule{
			frontPortRule("dcim/front-ports", "dcim/rear-ports"),
			frontPortRule("dcim/front-port-templates", "dcim/rear-port-templates"),
		}, nil
	}
	return nil, fmt.Errorf("moving NetBox %s data to %s has no verified conversion rules", src, dst)
}

// CheckVersions refuses a pair koc cannot move: an older destination, a
// source outside the registry, or a pair without verified rules.
func CheckVersions(src, dst string) error {
	if compareVersions(src, dst) > 0 {
		return fmt.Errorf("destination NetBox %s is older than the source %s", dst, src)
	}
	if majorMinor(src) != generatedVersion {
		return fmt.Errorf("source NetBox %s is not supported: the model registry is for %s", src, generatedVersion)
	}
	_, err := rulesFor(majorMinor(src), majorMinor(dst))
	return err
}

// frontPortRule: NetBox 4.5 replaced a front port's single rear_port and
// rear_port_position with a rear_ports mapping list and a positions count.
func frontPortRule(endpoint, rearEndpoint string) rule {
	return rule{
		endpoint: endpoint,
		fields: func(fs []Field) []Field {
			out := slices.DeleteFunc(slices.Clone(fs), func(f Field) bool {
				return f.Name == "rear_port" || f.Name == "rear_port_position"
			})
			return append(out, Field{Name: "positions"}, Field{Name: "rear_ports"})
		},
		src: func(o Object) {
			rp, pos := o["rear_port"], o["rear_port_position"]
			delete(o, "rear_port")
			delete(o, "rear_port_position")
			o["positions"] = json.Number("1")
			o["rear_ports"] = []any{}
			if rp != nil {
				o["rear_ports"] = []any{map[string]any{"position": json.Number("1"), "rear_port": rp, "rear_port_position": pos}}
			}
		},
		dst: func(o Object) {
			list, _ := o["rear_ports"].([]any)
			for _, item := range list {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if id, ok := m["rear_port"].(json.Number); ok {
					m["rear_port"] = map[string]any{"id": id, "url": "/api/" + rearEndpoint + "/" + id.String() + "/"}
				}
			}
		},
	}
}

// index resolves references of one side to natural keys.
type index struct {
	reg  *Registry
	byID map[string]map[string]Object
	memo map[string]string
}

func newIndex(reg *Registry, snap Snapshot) *index {
	x := &index{reg: reg, byID: map[string]map[string]Object{}, memo: map[string]string{}}
	for ep, objs := range snap {
		ids := map[string]Object{}
		for _, o := range objs {
			ids[idString(o["id"])] = o
		}
		x.byID[ep] = ids
	}
	return x
}

func idString(v any) string {
	switch t := v.(type) {
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case string:
		return t
	}
	return fmt.Sprint(v)
}

// ref is the natural key of endpoint/id; an object this side did not read
// keeps a placeholder that compares equal on both sides.
func (x *index) ref(ep, id string) string {
	memo := ep + "#" + id
	if k, ok := x.memo[memo]; ok {
		return k
	}
	m := x.reg.Model(ep)
	o := x.byID[ep][id]
	if m == nil || o == nil || m.Skip != "" {
		// Not memoized: during an apply the object may be read later.
		return ep + "{?}"
	}
	x.memo[memo] = ep + "{cycle}"
	k, _ := x.key(m, o)
	x.memo[memo] = k
	return k
}

// looseMatch finds the one destination object that o matches on m's required
// key fields alone, when an optional key field (a cluster's group, a device's
// tenant) changed on the source after an earlier run. Only objects no source
// object claims by its full key, and not yet taken, are candidates.
func (p *planner) looseMatch(m *Model, o Object, dst []Object, srcKeys, taken map[string]bool) Object {
	var required []string
	for _, k := range m.Key {
		if strings.HasPrefix(k, "!") {
			required = append(required, k)
		}
	}
	if len(required) == len(m.Key) || len(required) == 0 {
		return nil
	}
	lm := *m
	lm.Key = required
	want, ok := p.src.key(&lm, o)
	if !ok {
		return nil
	}
	var found Object
	for _, d := range dst {
		if full, ok := p.dst.key(m, d); ok && srcKeys[full] || taken[idString(d["id"])] {
			continue
		}
		if k, ok := p.dst.key(&lm, d); ok && k == want {
			if found != nil {
				return nil
			}
			found = d
		}
	}
	return found
}

// looseKey is the destination key of o's loose match, else k.
func (p *planner) looseKey(m *Model, o Object, k string, dst []Object, srcKeys, taken map[string]bool) string {
	d := p.looseMatch(m, o, dst, srcKeys, taken)
	if d == nil {
		return k
	}
	taken[idString(d["id"])] = true
	dk, _ := p.dst.key(m, d)
	return dk
}

// key is m's natural key of o; ok is false when a required part is empty.
func (x *index) key(m *Model, o Object) (string, bool) {
	var b strings.Builder
	b.WriteString(m.Endpoint + "{")
	ok := true
	for i, name := range m.Key {
		required := strings.HasPrefix(name, "!")
		name = strings.TrimPrefix(name, "!")
		f, found := m.Field(name)
		if !found {
			f = Field{Name: name}
		}
		v := x.value(f, o)
		if required && isEmpty(v) {
			ok = false
		}
		if i > 0 {
			b.WriteString(",")
		}
		s, _ := json.Marshal(v)
		b.WriteString(name + "=" + string(s))
	}
	b.WriteString("}")
	return b.String(), ok
}

func (x *index) value(f Field, o Object) any {
	if jsonFields[f.Name] {
		return o[f.Name]
	}
	switch f.Kind {
	case kindGeneric:
		ct, _ := o[f.Name+"_type"].(string)
		if ct == "" {
			return nil
		}
		return x.generic(ct, o[f.Name+"_id"])
	case kindFile:
		// the URL names the instance and NetBox may rename the file, so only
		// its presence is compared
		if isEmpty(o[f.Name]) {
			return nil
		}
		return true
	default:
		return x.norm(o[f.Name])
	}
}

func (x *index) generic(ct string, id any) string {
	t := x.reg.ByContentType(ct)
	if t == nil {
		return ct + "{?}"
	}
	return x.ref(t.Endpoint, idString(id))
}

// norm rewrites a value so both sides compare equal when they mean the same:
// references become natural keys, choices their value, lists are sorted.
func (x *index) norm(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return x.normMap(t)
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = x.norm(val)
		}
		sort.Slice(out, func(i, j int) bool { return canon(out[i]) < canon(out[j]) })
		return out
	case json.Number:
		if f, err := t.Float64(); err == nil {
			return json.Number(strconv.FormatFloat(f, 'f', -1, 64))
		}
		return t
	}
	return v
}

func (x *index) normMap(t map[string]any) any {
	if ct, ok := t["object_type"].(string); ok && t["object_id"] != nil {
		return x.generic(ct, t["object_id"])
	}
	if u, ok := t["url"].(string); ok && t["id"] != nil {
		if ep := endpointOf(u); ep != "" {
			return x.ref(ep, idString(t["id"]))
		}
	}
	if _, ok := t["value"]; ok && len(t) <= 2 {
		if _, ok := t["label"]; ok || len(t) == 1 {
			return x.norm(t["value"])
		}
	}
	out := make(map[string]any, len(t))
	for k, val := range t {
		switch k {
		case "id", "url", "display", "display_url":
			continue
		}
		out[k] = x.norm(val)
	}
	return out
}

func canon(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// endpointOf extracts "app/endpoint" from an object URL.
func endpointOf(u string) string {
	i := strings.Index(u, "/api/")
	if i < 0 {
		return ""
	}
	parts := strings.Split(strings.Trim(u[i+len("/api/"):], "/"), "/")
	if len(parts) != 3 {
		return ""
	}
	return parts[0] + "/" + parts[1]
}

func isEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}
	return false
}

func equalValues(a, b any) bool {
	if isEmpty(a) && isEmpty(b) {
		return true
	}
	return canon(a) == canon(b)
}

// diff lists the fields of src that the destination object does not match.
// Custom fields are compared one by one, only those the source has.
func (p *planner) diff(fields []Field, src, dst Object) []string {
	var out []string
	for _, f := range fields {
		if jsonFields[f.Name] {
			if canon(src[f.Name]) != canon(dst[f.Name]) {
				out = append(out, f.Name)
			}
			continue
		}
		if f.Name == "custom_fields" {
			sc, _ := src["custom_fields"].(map[string]any)
			dc, _ := dst["custom_fields"].(map[string]any)
			for _, k := range slices.Sorted(maps.Keys(sc)) {
				if !equalValues(p.src.norm(sc[k]), p.dst.norm(dc[k])) {
					out = append(out, "custom_fields."+k)
				}
			}
			continue
		}
		if !equalValues(p.src.value(f, src), p.dst.value(f, dst)) {
			out = append(out, f.Name)
		}
	}
	return out
}

type planner struct {
	reg      *Registry
	src, dst *index
	// created holds "endpoint#id" of source objects the plan creates.
	created map[string]bool
	// templates holds "endpoint|type field|type id|name" of source templates.
	templates map[string]bool
	// unresolved holds "endpoint#id" of source objects that cannot be matched,
	// with the reason; it spreads to everything that references them.
	unresolved map[string]string
}

type target struct{ ep, id string }

// refsIn lists what o's compared fields point at; a generic reference to a
// model outside the registry keeps its content type as ep.
func (p *planner) refsIn(fields []Field, o Object) []target {
	var out []target
	for _, f := range fields {
		if jsonFields[f.Name] {
			continue
		}
		if f.Kind == kindGeneric {
			ct, _ := o[f.Name+"_type"].(string)
			if ct == "" {
				continue
			}
			ep := ct
			if t := p.reg.ByContentType(ct); t != nil {
				ep = t.Endpoint
			}
			out = append(out, target{ep, idString(o[f.Name+"_id"])})
			continue
		}
		out = p.walkRefs(o[f.Name], out)
	}
	return out
}

func (p *planner) walkRefs(v any, out []target) []target {
	switch t := v.(type) {
	case map[string]any:
		if ct, ok := t["object_type"].(string); ok && t["object_id"] != nil {
			ep := ct
			if m := p.reg.ByContentType(ct); m != nil {
				ep = m.Endpoint
			}
			return append(out, target{ep, idString(t["object_id"])})
		}
		if u, ok := t["url"].(string); ok && t["id"] != nil {
			if ep := endpointOf(u); ep != "" {
				return append(out, target{ep, idString(t["id"])})
			}
		}
		for _, val := range t {
			out = p.walkRefs(val, out)
		}
	case []any:
		for _, val := range t {
			out = p.walkRefs(val, out)
		}
	}
	return out
}

// resolveSources marks source objects without a usable key, then, until
// nothing changes, every object referencing a marked, missing or unmoved one.
func (p *planner) resolveSources(src Snapshot, fields map[string][]Field) {
	p.unresolved = map[string]string{}
	for _, m := range p.reg.Models {
		if m.Skip == "" {
			p.markKeyless(m, src[m.Endpoint])
		}
	}
	for changed := true; changed; {
		changed = false
		for _, m := range p.reg.Models {
			if m.Skip != "" {
				continue
			}
			for _, o := range src[m.Endpoint] {
				self := m.Endpoint + "#" + idString(o["id"])
				if p.unresolved[self] != "" {
					continue
				}
				if reason := p.unresolvedRef(fields[m.Endpoint], o); reason != "" {
					p.unresolved[self] = reason
					changed = true
				}
			}
		}
	}
}

func (p *planner) markKeyless(m *Model, objs []Object) {
	count := map[string]int{}
	keyOf := map[string]string{}
	for _, o := range objs {
		if k, ok := p.src.key(m, o); ok {
			count[k]++
			keyOf[idString(o["id"])] = k
		}
	}
	for _, o := range objs {
		id := idString(o["id"])
		if k, ok := keyOf[id]; !ok || count[k] > 1 {
			p.unresolved[m.Endpoint+"#"+id] = "has no unique key"
		}
	}
}

func (p *planner) unresolvedRef(fields []Field, o Object) string {
	for _, t := range p.refsIn(fields, o) {
		m := p.reg.Model(t.ep)
		switch {
		case m == nil || m.Skip != "":
			return "refers to " + t.ep + ", which is not moved"
		case p.src.byID[t.ep][t.id] == nil:
			return fmt.Sprintf("refers to %s #%s, missing from the source snapshot", t.ep, t.id)
		case p.unresolved[t.ep+"#"+t.id] != "":
			return fmt.Sprintf("refers to %s %q, which is unresolved", t.ep, describe(t.ep, p.src.byID[t.ep][t.id]))
		}
	}
	return ""
}

// componentTemplates: creating a device or module creates these components
// from its type's templates, so the plan must not count them as separate writes.
var componentTemplates = map[string]string{
	"dcim/console-ports":        "dcim/console-port-templates",
	"dcim/console-server-ports": "dcim/console-server-port-templates",
	"dcim/power-ports":          "dcim/power-port-templates",
	"dcim/power-outlets":        "dcim/power-outlet-templates",
	"dcim/interfaces":           "dcim/interface-templates",
	"dcim/front-ports":          "dcim/front-port-templates",
	"dcim/rear-ports":           "dcim/rear-port-templates",
	"dcim/device-bays":          "dcim/device-bay-templates",
	"dcim/module-bays":          "dcim/module-bay-templates",
}

func refID(v any) string {
	if m, ok := v.(map[string]any); ok && m["id"] != nil {
		return idString(m["id"])
	}
	return ""
}

func (p *planner) indexTemplates(src Snapshot) {
	p.templates = map[string]bool{}
	for _, tmpl := range componentTemplates {
		for _, o := range src[tmpl] {
			for _, field := range []string{"device_type", "module_type"} {
				if id := refID(o[field]); id != "" {
					p.templates[fmt.Sprintf("%s|%s|%s|%v", tmpl, field, id, o["name"])] = true
				}
			}
		}
	}
}

// fromTemplate reports whether the source component o comes with a parent
// the plan creates: a module's from the module type, else a device's from the device type.
func (p *planner) fromTemplate(ep string, o Object) bool {
	tmpl, ok := componentTemplates[ep]
	if !ok {
		return false
	}
	parentEP, parentID, typeField := "dcim/devices", refID(o["device"]), "device_type"
	if id := refID(o["module"]); id != "" {
		parentEP, parentID, typeField = "dcim/modules", id, "module_type"
	}
	if !p.created[parentEP+"#"+parentID] {
		return false
	}
	parent := p.src.byID[parentEP][parentID]
	return p.templates[fmt.Sprintf("%s|%s|%s|%v", tmpl, typeField, refID(parent[typeField]), o["name"])]
}

// BuildPlan compares src with dst model by model. Both snapshots must hold
// every endpoint the registry moves; srcCounts gives skipped endpoints' sizes.
func BuildPlan(reg *Registry, srcVersion, dstVersion string, src, dst Snapshot, srcCounts map[string]int) (*Plan, error) {
	rules, err := rulesFor(majorMinor(srcVersion), majorMinor(dstVersion))
	if err != nil {
		return nil, err
	}
	fields := map[string][]Field{}
	for _, m := range reg.Models {
		fields[m.Endpoint] = m.Fields
	}
	src, dst = cloneSnapshot(src), cloneSnapshot(dst)
	for _, r := range rules {
		fields[r.endpoint] = r.fields(fields[r.endpoint])
		for _, o := range src[r.endpoint] {
			r.src(o)
		}
		for _, o := range dst[r.endpoint] {
			r.dst(o)
		}
	}
	p := &planner{reg: reg, src: newIndex(reg, src), dst: newIndex(reg, dst), created: map[string]bool{}}
	p.indexTemplates(src)
	p.resolveSources(src, fields)
	plan := &Plan{}
	for _, m := range reg.Models {
		s := Summary{Endpoint: m.Endpoint, Source: len(src[m.Endpoint]), Skip: m.Skip}
		if m.Skip != "" {
			s.Source = srcCounts[m.Endpoint]
			plan.Summaries = append(plan.Summaries, s)
			continue
		}
		p.planModel(m, fields[m.Endpoint], src[m.Endpoint], dst[m.Endpoint], &s, plan)
		plan.Summaries = append(plan.Summaries, s)
	}
	return plan, nil
}

func (p *planner) planModel(m *Model, fields []Field, src, dst []Object, s *Summary, plan *Plan) {
	dstByKey := map[string][]Object{}
	for _, o := range dst {
		if k, ok := p.dst.key(m, o); ok {
			dstByKey[k] = append(dstByKey[k], o)
		}
	}
	srcByKey := map[string]int{}
	for _, o := range src {
		if k, ok := p.src.key(m, o); ok {
			srcByKey[k]++
		}
	}
	matched, taken := map[string]bool{}, map[string]bool{}
	srcKeys := map[string]bool{}
	for k := range srcByKey {
		srcKeys[k] = true
	}
	for _, o := range src {
		c := Change{Endpoint: m.Endpoint, Object: describe(m.Endpoint, o)}
		k, ok := p.src.key(m, o)
		if ok && len(dstByKey[k]) == 0 && p.unresolved[m.Endpoint+"#"+idString(o["id"])] == "" {
			k = p.looseKey(m, o, k, dst, srcKeys, taken)
		}
		switch {
		case !ok:
			c.Action, c.Detail = ActionNoKey, "a key field is empty: "+strings.Join(m.Key, ", ")
			s.Unmatched++
		case srcByKey[k] > 1:
			c.Action, c.Detail = ActionAmbiguous, fmt.Sprintf("%d source objects share its key", srcByKey[k])
			s.Unmatched++
		case p.unresolved[m.Endpoint+"#"+idString(o["id"])] != "":
			c.Action, c.Detail = ActionUnresolved, p.unresolved[m.Endpoint+"#"+idString(o["id"])]
			s.Unmatched++
		case len(dstByKey[k]) > 1:
			c.Action, c.Detail = ActionAmbiguous, fmt.Sprintf("%d destination objects share its key", len(dstByKey[k]))
			s.Unmatched++
			matched[k] = true
		case len(dstByKey[k]) == 0:
			c.Action = ActionCreate
			p.created[m.Endpoint+"#"+idString(o["id"])] = true
			if p.fromTemplate(m.Endpoint, o) {
				c.Detail = "comes with its parent from the type's template"
				s.FromTemplate++
			}
			s.Create++
		default:
			matched[k] = true
			if d := p.diff(fields, o, dstByKey[k][0]); len(d) > 0 {
				c.Action, c.Detail = ActionUpdate, strings.Join(d, ", ")
				s.Update++
			} else {
				c.Action = ActionSame
				s.Same++
			}
		}
		plan.Changes = append(plan.Changes, c)
	}
	for k, objs := range dstByKey {
		if !matched[k] {
			s.DestinationOnly += len(objs)
		}
	}
}

// describe names an object the way the source UI shows it, a component with its parent.
func describe(ep string, o Object) string {
	d, _ := o["display"].(string)
	var parents []string
	switch {
	case strings.HasSuffix(ep, "-templates"):
		parents = []string{"device_type", "module_type"}
	case ep != "virtualization/virtual-machines":
		parents = []string{"device", "virtual_machine"}
	}
	for _, parent := range parents {
		if pm, ok := o[parent].(map[string]any); ok {
			if pd, ok := pm["display"].(string); ok && pd != "" {
				return pd + " / " + d
			}
		}
	}
	return d
}

func cloneSnapshot(s Snapshot) Snapshot {
	out := make(Snapshot, len(s))
	for ep, objs := range s {
		c := make([]Object, len(objs))
		for i, o := range objs {
			c[i] = deepCopy(o).(map[string]any) //nolint:forcetypeassert // deepCopy keeps the type of a map
		}
		out[ep] = c
	}
	return out
}

func deepCopy(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = deepCopy(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = deepCopy(val)
		}
		return out
	}
	return v
}

func majorMinor(v string) string {
	p := versionParts(v)
	return fmt.Sprintf("%d.%d", p[0], p[1])
}

func compareVersions(a, b string) int {
	pa, pb := versionParts(a), versionParts(b)
	for i := range pa {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func versionParts(v string) [3]int {
	var out [3]int
	v, _, _ = strings.Cut(v, "-")
	for i, p := range strings.SplitN(v, ".", 3) {
		out[i], _ = strconv.Atoi(p)
	}
	return out
}
