package netbox

import "testing"

func TestPlanPreservesJSONData(t *testing.T) {
	for _, tc := range []struct {
		name     string
		src, dst any
	}{
		{"metadata keys", map[string]any{"id": "new", "url": "new", "display": "new"}, map[string]any{"id": "old", "url": "old", "display": "old"}},
		{"array order", map[string]any{"servers": []any{"primary", "secondary"}}, map[string]any{"servers": []any{"secondary", "primary"}}},
		{"reference-like data", map[string]any{"id": "42", "url": "https://example.com/api/dcim/sites/42/"}, map[string]any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := &side{snap: Snapshot{}}, &side{snap: Snapshot{}, offset: 100}
			src.add("extras/config-contexts", Object{"name": "config", "data": tc.src})
			dst.add("extras/config-contexts", Object{"name": "config", "data": tc.dst})
			p := plan(t, "4.3.5", "4.6.0", src.snap, dst.snap)
			if len(p.Changes) != 1 || p.Changes[0].Action != ActionUpdate || p.Changes[0].Detail != "data" {
				t.Fatalf("changes = %+v; want update of data", p.Changes)
			}
		})
	}
}

func TestCustomJSONKeepsReferenceLikeData(t *testing.T) {
	src, dst := region(0, "1500"), region(100, "1500")
	for _, s := range []*side{src, dst} {
		s.add("extras/custom-fields", Object{"name": "payload", "type": choice("json"), "object_types": []any{"dcim.device"}})
	}
	src.snap["dcim/devices"][0]["custom_fields"].(map[string]any)["payload"] = map[string]any{"id": "42", "url": "https://example.com/api/dcim/sites/42/", "value": "new"}
	dst.snap["dcim/devices"][0]["custom_fields"].(map[string]any)["payload"] = map[string]any{"id": "42", "url": "https://example.com/api/dcim/sites/42/", "value": "old"}
	c := actions(plan(t, "4.3.5", "4.6.0", src.snap, dst.snap))["dcim/devices node-1"]
	if c.Action != ActionUpdate || c.Detail != "custom_fields.payload" {
		t.Fatalf("device = %+v; want update of custom JSON", c)
	}
}

func TestChoiceOrderIsData(t *testing.T) {
	src, dst := &side{snap: Snapshot{}}, &side{snap: Snapshot{}, offset: 100}
	src.add("extras/custom-field-choice-sets", Object{"name": "ordered", "order_alphabetically": false, "extra_choices": []any{[]any{"b", "B"}, []any{"a", "A"}}})
	dst.add("extras/custom-field-choice-sets", Object{"name": "ordered", "order_alphabetically": false, "extra_choices": []any{[]any{"a", "A"}, []any{"b", "B"}}})
	c := actions(plan(t, "4.3.5", "4.6.0", src.snap, dst.snap))["extras/custom-field-choice-sets ordered"]
	if c.Action != ActionUpdate || c.Detail != "extra_choices" {
		t.Fatalf("choice order = %+v", c)
	}
}

func TestCustomObjectDefaultUsesNaturalKey(t *testing.T) {
	for _, multi := range []bool{false, true} {
		src, dst := &side{snap: Snapshot{}}, &side{snap: Snapshot{}, offset: 100}
		a := src.add("dcim/sites", Object{"name": "A", "slug": "a"})
		dst.add("dcim/sites", Object{"name": "A", "slug": "a"})
		wrong := dst.add("dcim/sites", Object{"name": "B", "slug": "b"})
		wrong["id"] = a["id"]
		typ := "object"
		def := a["id"]
		if multi {
			typ = "multiobject"
			def = []any{a["id"]}
		}
		for _, s := range []*side{src, dst} {
			s.add("extras/custom-fields", Object{"name": "default-site", "type": choice(typ), "related_object_type": "dcim.site", "default": def})
		}
		c := actions(plan(t, "4.3.5", "4.6.0", src.snap, dst.snap))["extras/custom-fields default-site"]
		if c.Action != ActionUpdate || c.Detail != "default" {
			t.Fatalf("%s default = %+v", typ, c)
		}
	}
}

func TestCustomJSONDefaultDistinguishesNull(t *testing.T) {
	src, dst := &side{snap: Snapshot{}}, &side{snap: Snapshot{}, offset: 100}
	src.add("extras/custom-fields", Object{"name": "json-default", "type": choice("json"), "default": map[string]any{}})
	dst.add("extras/custom-fields", Object{"name": "json-default", "type": choice("json"), "default": nil})
	c := actions(plan(t, "4.3.5", "4.6.0", src.snap, dst.snap))["extras/custom-fields json-default"]
	if c.Action != ActionUpdate || c.Detail != "default" {
		t.Fatalf("JSON default=%+v", c)
	}
}
