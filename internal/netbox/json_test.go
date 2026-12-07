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
