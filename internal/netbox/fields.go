package netbox

import (
	"encoding/json"
	"sort"
	"strconv"
)

func choiceValue(v any) any {
	if m, ok := v.(map[string]any); ok {
		return m["value"]
	}
	return v
}

func (x *index) customField(name string) Field {
	f := Field{Name: name, Kind: kindJSON}
	for _, o := range x.byID["extras/custom-fields"] {
		if o["name"] != name {
			continue
		}
		return x.definitionField(o, name)
	}
	return f
}

func (x *index) customValue(name string, v any) any {
	return x.value(x.customField(name), Object{name: v})
}

func (x *index) value(f Field, o Object) any {
	v := o[f.Name]
	switch f.Kind {
	case kindCustomDefault:
		return x.value(x.definitionField(o, f.Name), o)
	case kindChoice:
		return choiceValue(v)
	case kindJSON:
		return v
	case kindValue:
		return scalar(v)
	case kindFile:
		if isEmpty(v) {
			return nil
		}
		return o["_koc_media_"+f.Name]
	case kindRef:
		if isEmpty(v) {
			return nil
		}
		return x.ref(f.Target, referenceID(v))
	case kindRefList, kindSet, kindGenericList, kindRearPorts:
		return x.listValue(f, v)
	case kindGeneric:
		ct, _ := o[f.Name+"_type"].(string)
		if ct == "" {
			return nil
		}
		return x.generic(ct, o[f.Name+"_id"])
	}
	return v
}

func scalar(v any) any {
	if n, ok := v.(json.Number); ok {
		if f, err := n.Float64(); err == nil {
			return json.Number(strconv.FormatFloat(f, 'f', -1, 64))
		}
	}
	return v
}
func referenceID(v any) string {
	if m, ok := v.(map[string]any); ok {
		return idString(m["id"])
	}
	return idString(v)
}
func (x *index) generic(ct string, id any) string {
	if m := x.reg.ByContentType(ct); m != nil {
		return x.ref(m.Endpoint, idString(id))
	}
	return ct + "{?}"
}

func (x *index) fieldRefs(f Field, v any, o Object) []target {
	if isEmpty(v) && f.Kind != kindGeneric {
		return nil
	}
	switch f.Kind {
	case kindCustomDefault:
		return x.fieldRefs(x.definitionField(o, f.Name), v, o)
	case kindRef:
		return []target{{f.Target, referenceID(v)}}
	case kindGeneric:
		ct, _ := o[f.Name+"_type"].(string)
		if ct == "" {
			return nil
		}
		ep := ct
		if m := x.reg.ByContentType(ct); m != nil {
			ep = m.Endpoint
		}
		return []target{{ep, idString(o[f.Name+"_id"])}}
	case kindCustom:
		var out []target
		for name, item := range asMap(v) {
			out = append(out, x.fieldRefs(x.customField(name), item, nil)...)
		}
		return out
	case kindRefList, kindGenericList, kindRearPorts:
		var out []target
		list, _ := v.([]any)
		for _, item := range list {
			out = append(out, x.itemRef(f, item))
		}
		return out
	}
	return nil
}
func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

func (a *applier) writeValue(f Field, v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch f.Kind {
	case kindChoice:
		return choiceValue(v), nil
	case kindRef:
		id, err := a.mapped(f.Target, referenceID(v))
		return json.Number(id), err
	case kindRefList, kindGenericList, kindRearPorts:
		list, _ := v.([]any)
		out := make([]any, 0, len(list))
		for _, item := range list {
			w, err := a.writeItem(f, item)
			if err != nil {
				return nil, err
			}
			out = append(out, w)
		}
		return out, nil
	}
	return v, nil
}

func (x *index) listValue(f Field, v any) []any {
	list, _ := v.([]any)
	out := make([]any, 0, len(list))
	for _, item := range list {
		out = append(out, x.itemValue(f, item))
	}
	sort.Slice(out, func(i, j int) bool { return canon(out[i]) < canon(out[j]) })
	return out
}
func (x *index) itemValue(f Field, item any) any {
	switch f.Kind {
	case kindRefList:
		return x.ref(f.Target, referenceID(item))
	case kindGenericList:
		m := asMap(item)
		ct, _ := m["object_type"].(string)
		return x.generic(ct, m["object_id"])
	case kindRearPorts:
		m := asMap(deepCopy(item))
		m["rear_port"] = x.ref(f.Target, referenceID(m["rear_port"]))
		return m
	}
	return item
}

func (x *index) itemRef(f Field, item any) target {
	switch f.Kind {
	case kindRefList:
		return target{f.Target, referenceID(item)}
	case kindRearPorts:
		return target{f.Target, referenceID(asMap(item)["rear_port"])}
	}
	m := asMap(item)
	ct, _ := m["object_type"].(string)
	ep := ct
	if model := x.reg.ByContentType(ct); model != nil {
		ep = model.Endpoint
	}
	return target{ep, idString(m["object_id"])}
}

func (a *applier) writeItem(f Field, item any) (any, error) {
	switch f.Kind {
	case kindRefList:
		return a.writeValue(Field{Kind: kindRef, Target: f.Target}, item)
	case kindRearPorts:
		m := asMap(deepCopy(item))
		v, err := a.writeValue(Field{Kind: kindRef, Target: f.Target}, m["rear_port"])
		m["rear_port"] = v
		return m, err
	}
	m := asMap(item)
	ct, _ := m["object_type"].(string)
	id, err := a.mapped(a.endpointOfType(ct), idString(m["object_id"]))
	return map[string]any{"object_type": ct, "object_id": json.Number(id)}, err
}

func (x *index) definitionField(o Object, name string) Field {
	f := Field{Name: name, Kind: kindJSON}
	typ := choiceValue(o["type"])
	if typ != "object" && typ != "multiobject" {
		return f
	}
	ct, _ := o["related_object_type"].(string)
	if m := x.reg.ByContentType(ct); m != nil {
		f.Target = m.Endpoint
	}
	f.Kind = kindRef
	if typ == "multiobject" {
		f.Kind = kindRefList
	}
	return f
}
