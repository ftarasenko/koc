package netbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
)

// Actions of an applied plan.
const (
	ActionCreated Action = "created"
	ActionUpdated Action = "updated"
	ActionFailed  Action = "failed"
)

// jsonFields hold free-form JSON: their maps are data, never references or choices.
var jsonFields = map[string]bool{
	"local_context_data": true, "data": true, "parameters": true, "constraints": true,
	"default": true, "related_object_filter": true, "conditions": true, "action_data": true,
}

// applier writes a source snapshot into the destination. It matches objects by
// natural key against the destination as it is when each endpoint's turn comes,
// so a rerun after a failure, or over a partly filled destination, continues
// where the data stands instead of duplicating it.
type applier struct {
	*planner
	srcC, dstC *Client
	fields     map[string][]Field
	dstRules   map[string]rule
	dstSnap    Snapshot
	// ids maps "endpoint#source id" to the destination id.
	ids     map[string]string
	changes map[string]*Change
	// srcKeys and taken serve looseMatch for the model pass 1 is on.
	srcKeys, taken map[string]bool
	userID         string // the destination token's user, once asked
	order          []string
}

// Apply moves src into the destination behind dst: pass 1 creates and updates
// objects in dependency order without their deferred fields, pass 2 sets every
// field still differing (deferred ones, references in custom fields). Objects
// that cannot be matched or placed are reported, not written. The result has
// one change per source object; an error is returned only when the run cannot go on.
func Apply(ctx context.Context, reg *Registry, srcC, dstC *Client, srcVersion, dstVersion string,
	src Snapshot, srcCounts map[string]int) (*Plan, error) {
	rules, err := rulesFor(majorMinor(srcVersion), majorMinor(dstVersion))
	if err != nil {
		return nil, err
	}
	a := &applier{srcC: srcC, dstC: dstC, fields: map[string][]Field{}, dstRules: map[string]rule{},
		dstSnap: Snapshot{}, ids: map[string]string{}, changes: map[string]*Change{}}
	for _, m := range reg.Models {
		a.fields[m.Endpoint] = m.Fields
	}
	src = cloneSnapshot(src)
	for _, r := range rules {
		a.fields[r.endpoint] = r.fields(a.fields[r.endpoint])
		for _, o := range src[r.endpoint] {
			r.src(o)
		}
		a.dstRules[r.endpoint] = r
	}
	a.planner = &planner{reg: reg, src: newIndex(reg, src), dst: newIndex(reg, a.dstSnap), created: map[string]bool{}}
	a.resolveSources(src, a.fields)

	for _, m := range reg.Models {
		if m.Skip == "" {
			if err := a.pass1(ctx, m, src[m.Endpoint]); err != nil {
				return nil, err
			}
		}
	}
	for _, m := range reg.Models {
		if m.Skip == "" {
			if err := a.pass2(ctx, m, src[m.Endpoint]); err != nil {
				return nil, err
			}
		}
	}
	return a.result(reg, src, srcCounts), nil
}

// refresh re-reads one destination endpoint: creating a device or module adds
// components from its type's templates, which only a fresh read shows.
func (a *applier) refresh(ctx context.Context, m *Model) error {
	objs, err := a.dstC.List(ctx, m.Endpoint, m.Query)
	if err != nil {
		return fmt.Errorf("reading the destination's %s: %w", m.Endpoint, err)
	}
	if r, ok := a.dstRules[m.Endpoint]; ok {
		for _, o := range objs {
			r.dst(o)
		}
	}
	a.dstSnap[m.Endpoint] = objs
	ids := map[string]Object{}
	for _, o := range objs {
		ids[idString(o["id"])] = o
	}
	a.dst.byID[m.Endpoint] = ids
	return nil
}

func (a *applier) record(m *Model, o Object, action Action, detail string) {
	key := m.Endpoint + "#" + idString(o["id"])
	if c, ok := a.changes[key]; ok {
		// Pass 2 only adds to what pass 1 did.
		if action == ActionFailed || c.Action == ActionSame {
			c.Action, c.Detail = action, detail
		} else if detail != "" && action == ActionUpdated {
			c.Detail = strings.TrimPrefix(c.Detail+"; "+detail, "; ")
		}
		return
	}
	a.order = append(a.order, key)
	a.changes[key] = &Change{Endpoint: m.Endpoint, Object: describe(m.Endpoint, o), Action: action, Detail: detail}
}

func (a *applier) pass1(ctx context.Context, m *Model, objs []Object) error {
	if err := a.refresh(ctx, m); err != nil {
		return err
	}
	byKey := map[string][]Object{}
	for _, d := range a.dstSnap[m.Endpoint] {
		if k, ok := a.dst.key(m, d); ok {
			byKey[k] = append(byKey[k], d)
		}
	}
	a.srcKeys, a.taken = map[string]bool{}, map[string]bool{}
	for _, o := range objs {
		if k, ok := a.src.key(m, o); ok {
			a.srcKeys[k] = true
		}
	}
	fields := slices.DeleteFunc(slices.Clone(a.fields[m.Endpoint]), func(f Field) bool { return m.Deferred[f.Name] })
	if m.Endpoint == "dcim/modules" {
		objs = a.byNesting(objs)
	}
	for _, o := range a.selfOrder(m, objs) {
		if m.Endpoint == "dcim/module-bays" && refID(o["module"]) != "" {
			continue // placed with its module, see moduleBays
		}
		a.place(ctx, m, fields, byKey, o)
		if m.Endpoint == "dcim/modules" && a.ids[m.Endpoint+"#"+idString(o["id"])] != "" {
			if err := a.moduleBays(ctx, o); err != nil {
				return err
			}
		}
	}
	if m.Endpoint == "dcim/modules" {
		a.orphanBays()
	}
	return nil
}

// place creates source object o, or updates the destination object with its key.
func (a *applier) place(ctx context.Context, m *Model, fields []Field, byKey map[string][]Object, o Object) {
	self := m.Endpoint + "#" + idString(o["id"])
	if reason := a.unresolved[self]; reason != "" {
		action := ActionUnresolved
		if _, ok := a.src.key(m, o); !ok {
			action = ActionNoKey
		}
		a.record(m, o, action, reason)
		return
	}
	k, _ := a.src.key(m, o)
	match := byKey[k]
	if len(match) == 0 {
		if d := a.looseMatch(m, o, a.dstSnap[m.Endpoint], a.srcKeys, a.taken); d != nil {
			a.taken[idString(d["id"])] = true
			match = []Object{d}
		}
	}
	switch len(match) {
	case 0:
		created, err := a.create(ctx, m, fields, o)
		// an object whose file failed to upload exists all the same
		if created != nil {
			if r, ok := a.dstRules[m.Endpoint]; ok {
				r.dst(created)
			}
			a.ids[self] = idString(created["id"])
			a.dstSnap[m.Endpoint] = append(a.dstSnap[m.Endpoint], created)
			a.dst.byID[m.Endpoint][idString(created["id"])] = created
			byKey[k] = []Object{created}
		}
		if err != nil {
			a.record(m, o, ActionFailed, err.Error())
			return
		}
		a.record(m, o, ActionCreated, "")
	case 1:
		a.ids[self] = idString(match[0]["id"])
		a.update(ctx, m, fields, o, match[0], true)
	default:
		a.record(m, o, ActionAmbiguous, fmt.Sprintf("%d destination objects share its key", len(match)))
	}
}

// byNesting puts a module before the modules installed in its bays, whose
// bays exist only once it is installed.
func (a *applier) byNesting(objs []Object) []Object {
	depth := func(o Object) int {
		n := 0
		for seen := map[string]bool{}; ; n++ {
			bay := a.src.byID["dcim/module-bays"][refID(o["module_bay"])]
			parent := refID(bay["module"])
			if parent == "" || seen[parent] {
				return n
			}
			seen[parent] = true
			if o = a.src.byID["dcim/modules"][parent]; o == nil {
				return n
			}
		}
	}
	out := slices.Clone(objs)
	slices.SortStableFunc(out, func(x, y Object) int { return depth(x) - depth(y) })
	return out
}

// moduleBays places the bays of source module mod: installing it created
// those its type's templates name, the rest are created in it.
func (a *applier) moduleBays(ctx context.Context, mod Object) error {
	bm := a.reg.Model("dcim/module-bays")
	if err := a.refresh(ctx, bm); err != nil {
		return err
	}
	dstMod := a.ids["dcim/modules#"+idString(mod["id"])]
	srcBays := slices.Collect(maps.Values(a.src.byID[bm.Endpoint]))
	slices.SortFunc(srcBays, func(x, y Object) int { return strings.Compare(idString(x["id"]), idString(y["id"])) })
	for _, o := range srcBays {
		if refID(o["module"]) != idString(mod["id"]) {
			continue
		}
		self := bm.Endpoint + "#" + idString(o["id"])
		if reason := a.unresolved[self]; reason != "" {
			a.record(bm, o, ActionUnresolved, reason)
			continue
		}
		var match Object
		for _, d := range a.dstSnap[bm.Endpoint] {
			if refID(d["module"]) == dstMod && fmt.Sprint(d["name"]) == fmt.Sprint(o["name"]) {
				match = d
				break
			}
		}
		if match != nil {
			a.ids[self] = idString(match["id"])
			a.update(ctx, bm, a.fields[bm.Endpoint], o, match, true)
			continue
		}
		created, err := a.create(ctx, bm, a.fields[bm.Endpoint], o)
		if err != nil {
			a.record(bm, o, ActionFailed, err.Error())
			continue
		}
		a.ids[self] = idString(created["id"])
		a.dst.byID[bm.Endpoint][idString(created["id"])] = created
		a.record(bm, o, ActionCreated, "")
	}
	return nil
}

// orphanBays reports the bays of modules that were not placed.
func (a *applier) orphanBays() {
	bm := a.reg.Model("dcim/module-bays")
	for id, o := range a.src.byID[bm.Endpoint] {
		mod := refID(o["module"])
		if mod == "" || a.changes[bm.Endpoint+"#"+id] != nil {
			continue
		}
		if reason := a.unresolved[bm.Endpoint+"#"+id]; reason != "" {
			a.record(bm, o, ActionUnresolved, reason)
			continue
		}
		a.record(bm, o, ActionFailed, fmt.Sprintf("module: dcim/modules %q is %v", describe("dcim/modules", a.src.byID["dcim/modules"][mod]), errLater))
	}
}

func (a *applier) pass2(ctx context.Context, m *Model, objs []Object) error {
	if err := a.refresh(ctx, m); err != nil {
		return err
	}
	for _, o := range objs {
		id, ok := a.ids[m.Endpoint+"#"+idString(o["id"])]
		if !ok {
			continue
		}
		if d := a.dst.byID[m.Endpoint][id]; d != nil {
			a.update(ctx, m, a.fields[m.Endpoint], o, d, false)
		}
	}
	return nil
}

// update patches what differs between the source object and its destination match.
func (a *applier) update(ctx context.Context, m *Model, fields []Field, o, d Object, lenient bool) {
	diff := a.diff(fields, o, d)
	if len(diff) == 0 {
		a.record(m, o, ActionSame, "")
		return
	}
	body, err := a.body(m, o, diff, false, lenient)
	got, wrote := d, false
	if err == nil && len(body) > 0 {
		got, err = a.dstC.Update(ctx, m.Endpoint, idString(d["id"]), body)
		wrote = err == nil
	}
	if err == nil {
		var up Object
		if up, err = a.upload(ctx, m, o, got, diff); up != nil {
			got, wrote = up, true
		}
	}
	if wrote {
		if r, ok := a.dstRules[m.Endpoint]; ok {
			r.dst(got)
		}
		a.dst.byID[m.Endpoint][idString(got["id"])] = got
	}
	if err != nil {
		a.record(m, o, ActionFailed, err.Error())
		return
	}
	a.record(m, o, ActionUpdated, strings.Join(diff, ", "))
}

func (a *applier) create(ctx context.Context, m *Model, fields []Field, o Object) (Object, error) {
	var names []string
	for _, f := range fields {
		// an unset field is left to the destination's default: 4.6 refuses
		// null for choice fields that 4.3 returned as null (IKE mode)
		if v, present := o[f.Name]; (present && v != nil) || f.Kind == kindGeneric {
			names = append(names, f.Name)
		}
	}
	body, err := a.body(m, o, names, true, true)
	if err != nil {
		return nil, err
	}
	switch m.Endpoint {
	case "extras/image-attachments":
		return a.createImage(ctx, o, body)
	case "dcim/rack-reservations":
		// the source's user is not moved; the reservation is the token user's
		if a.userID == "" {
			if a.userID, err = a.dstC.UserID(ctx); err != nil {
				return nil, fmt.Errorf("the destination token's user: %w", err)
			}
		}
		body["user"] = json.Number(a.userID)
	case "dcim/modules":
		if a.placeholderWithoutPosition(o) {
			// NetBox 4.6 refuses to replicate such templates, which 4.3 allowed;
			// the module's components are moved from the source instead.
			body["replicate_components"] = false
		}
	}
	created, err := a.dstC.Create(ctx, m.Endpoint, body)
	if err != nil {
		return nil, err
	}
	up, err := a.upload(ctx, m, o, created, names)
	if up == nil {
		return created, err
	}
	return up, nil
}

// upload sends the files among o's fields names to the destination object d
// and returns it as stored, or nil when it sent nothing. A field the source
// leaves empty is not touched.
func (a *applier) upload(ctx context.Context, m *Model, o, d Object, names []string) (Object, error) {
	parts := map[string]File{}
	for _, n := range names {
		f, ok := fieldByName(a.fields[m.Endpoint], n)
		if !ok || !f.IsFile() {
			continue
		}
		u, _ := o[n].(string)
		if u == "" {
			continue
		}
		data, err := a.srcC.Download(ctx, u)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		parts[n] = File{Name: path.Base(u), Data: data}
	}
	if len(parts) == 0 {
		return nil, nil
	}
	return a.dstC.UploadFiles(ctx, m.Endpoint, idString(d["id"]), parts)
}

// placeholderWithoutPosition reports whether module o sits in a bay with no
// position while a template of its type names a component with {module}.
func (a *applier) placeholderWithoutPosition(o Object) bool {
	bay := a.src.byID["dcim/module-bays"][refID(o["module_bay"])]
	if bay == nil || !isEmpty(bay["position"]) {
		return false
	}
	typeID := refID(o["module_type"])
	for _, tmpl := range componentTemplates {
		for _, t := range a.src.byID[tmpl] {
			if refID(t["module_type"]) == typeID && strings.Contains(fmt.Sprint(t["name"]), "{module}") {
				return true
			}
		}
	}
	return false
}

func (a *applier) createImage(ctx context.Context, o, body Object) (Object, error) {
	u, _ := o["image"].(string)
	if u == "" {
		return nil, errors.New("the source attachment has no image")
	}
	img, err := a.srcC.Download(ctx, u)
	if err != nil {
		return nil, err
	}
	fields := map[string]string{}
	for k, v := range body {
		if v != nil {
			fields[k] = fmt.Sprint(v)
		}
	}
	return a.dstC.CreateImageAttachment(ctx, fields, path.Base(u), img)
}

// errLater marks a reference whose target is not on the destination yet; on
// create the field waits for pass 2 when it may, else the object fails.
var errLater = errors.New("not on the destination yet")

// body builds the request fields names of o, with references mapped to
// destination ids. When lenient (pass 1), a custom field whose target is not
// mapped yet is left out for pass 2; creating leaves empty generic fields out.
func (a *applier) body(m *Model, o Object, names []string, creating, lenient bool) (map[string]any, error) {
	body := map[string]any{}
	for _, name := range names {
		if cf, ok := strings.CutPrefix(name, "custom_fields."); ok {
			sc, _ := o["custom_fields"].(map[string]any)
			v, err := a.write(sc[cf])
			if errors.Is(err, errLater) && lenient {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("custom field %s: %w", cf, err)
			}
			cfs, _ := body["custom_fields"].(map[string]any)
			if cfs == nil {
				cfs = map[string]any{}
				body["custom_fields"] = cfs
			}
			cfs[cf] = v
			continue
		}
		f, ok := fieldByName(a.fields[m.Endpoint], name)
		if !ok || f.IsFile() {
			continue
		}
		if err := a.writeField(f, o, body, creating, lenient); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	if cfs, ok := body["custom_fields"].(map[string]any); ok && len(cfs) == 0 {
		delete(body, "custom_fields")
	}
	return body, nil
}

func fieldByName(fs []Field, name string) (Field, bool) {
	for _, f := range fs {
		if f.Name == name {
			return f, true
		}
	}
	return Field{}, false
}

func (a *applier) writeField(f Field, o Object, body map[string]any, creating, lenient bool) error {
	switch {
	case f.Kind == kindGeneric:
		ct, _ := o[f.Name+"_type"].(string)
		if ct == "" {
			if !creating {
				body[f.Name+"_type"], body[f.Name+"_id"] = nil, nil
			}
			return nil
		}
		id, err := a.mapped(a.endpointOfType(ct), idString(o[f.Name+"_id"]))
		if err != nil {
			return err
		}
		body[f.Name+"_type"], body[f.Name+"_id"] = ct, json.Number(id)
	case f.Name == "custom_fields":
		sc, _ := o["custom_fields"].(map[string]any)
		out := map[string]any{}
		for k, v := range sc {
			w, err := a.write(v)
			if errors.Is(err, errLater) && lenient {
				continue
			}
			if err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			out[k] = w
		}
		body["custom_fields"] = out
	case jsonFields[f.Name]:
		body[f.Name] = o[f.Name]
	default:
		v, err := a.write(o[f.Name])
		if err != nil {
			return err
		}
		body[f.Name] = v
	}
	return nil
}

func (a *applier) endpointOfType(ct string) string {
	if m := a.reg.ByContentType(ct); m != nil {
		return m.Endpoint
	}
	return ct
}

func (a *applier) mapped(ep, srcID string) (string, error) {
	if id, ok := a.ids[ep+"#"+srcID]; ok {
		return id, nil
	}
	name := ep + " #" + srcID
	if o := a.src.byID[ep][srcID]; o != nil {
		name = fmt.Sprintf("%s %q", ep, describe(ep, o))
	}
	return "", fmt.Errorf("%s is %w", name, errLater)
}

// write turns a source value into what the destination's API takes:
// references become destination ids, choices their value.
func (a *applier) write(v any) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		return a.writeMap(t)
	case []any:
		out := make([]any, 0, len(t))
		for _, val := range t {
			w, err := a.write(val)
			if err != nil {
				return nil, err
			}
			out = append(out, w)
		}
		return out, nil
	}
	return v, nil
}

func (a *applier) writeMap(t map[string]any) (any, error) {
	if ct, ok := t["object_type"].(string); ok && t["object_id"] != nil {
		id, err := a.mapped(a.endpointOfType(ct), idString(t["object_id"]))
		if err != nil {
			return nil, err
		}
		return map[string]any{"object_type": ct, "object_id": json.Number(id)}, nil
	}
	if u, ok := t["url"].(string); ok && t["id"] != nil {
		if ep := endpointOf(u); ep != "" {
			id, err := a.mapped(ep, idString(t["id"]))
			return json.Number(id), err
		}
	}
	if _, ok := t["value"]; ok && len(t) <= 2 {
		if _, ok := t["label"]; ok || len(t) == 1 {
			return t["value"], nil
		}
	}
	out := make(map[string]any, len(t))
	for k, val := range t {
		w, err := a.write(val)
		if err != nil {
			return nil, err
		}
		out[k] = w
	}
	return out, nil
}

// selfOrder puts objects before those of the same endpoint that reference
// them (tree parents, LAG and parent interfaces), so pass 1 can create both.
func (a *applier) selfOrder(m *Model, objs []Object) []Object {
	var self []Field
	for _, f := range a.fields[m.Endpoint] {
		if (f.Kind == kindRef || f.Kind == kindRefList) && f.Target == m.Endpoint && !m.Deferred[f.Name] {
			self = append(self, f)
		}
	}
	if len(self) == 0 {
		return objs
	}
	byID := map[string]Object{}
	for _, o := range objs {
		byID[idString(o["id"])] = o
	}
	out := make([]Object, 0, len(objs))
	state := map[string]int{} // 1 visiting, 2 done
	var visit func(o Object)
	visit = func(o Object) {
		id := idString(o["id"])
		if state[id] != 0 {
			return
		}
		state[id] = 1
		for _, f := range self {
			for _, t := range a.walkRefs(o[f.Name], nil) {
				if dep := byID[t.id]; dep != nil && t.ep == m.Endpoint {
					visit(dep)
				}
			}
		}
		state[id] = 2
		out = append(out, o)
	}
	for _, o := range objs {
		visit(o)
	}
	return out
}

func (a *applier) result(reg *Registry, src Snapshot, srcCounts map[string]int) *Plan {
	plan := &Plan{}
	for _, m := range reg.Models {
		s := Summary{Endpoint: m.Endpoint, Source: len(src[m.Endpoint]), Skip: m.Skip}
		if m.Skip != "" {
			s.Source = srcCounts[m.Endpoint]
			plan.Summaries = append(plan.Summaries, s)
			continue
		}
		for _, o := range src[m.Endpoint] {
			c := a.changes[m.Endpoint+"#"+idString(o["id"])]
			if c == nil {
				continue
			}
			plan.Changes = append(plan.Changes, *c)
			switch c.Action {
			case ActionCreated:
				s.Create++
			case ActionUpdated:
				s.Update++
			case ActionSame:
				s.Same++
			case ActionFailed:
				s.Failed++
			default:
				s.Unmatched++
			}
		}
		matched := map[string]bool{}
		for k, id := range a.ids {
			if strings.HasPrefix(k, m.Endpoint+"#") {
				matched[id] = true
			}
		}
		for _, d := range a.dstSnap[m.Endpoint] {
			if !matched[idString(d["id"])] {
				s.DestinationOnly++
			}
		}
		plan.Summaries = append(plan.Summaries, s)
	}
	return plan
}

// Failed counts the objects a run could not write.
func (p *Plan) Failed() int {
	n := 0
	for _, s := range p.Summaries {
		n += s.Failed
	}
	return n
}
