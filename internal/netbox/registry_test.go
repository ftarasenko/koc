package netbox

import "testing"

func TestRegistryOrder(t *testing.T) {
	for version, models := range map[string]map[string]genModel{generatedVersion: generated, generatedVersion46: generated46} {
		t.Run(version, func(t *testing.T) { checkRegistry(t, version, models) })
	}
	if _, err := NewRegistry("4.2"); err == nil {
		t.Error("registry for 4.2 accepted")
	}
}

func checkRegistry(t *testing.T, version string, models map[string]genModel) {
	r, err := NewRegistry(version)
	if err != nil {
		t.Fatal(err)
	}
	pos := map[string]int{}
	for i, m := range r.Models {
		pos[m.Endpoint] = i
	}
	if len(pos) != len(models) {
		t.Fatalf("registry has %d models, generated %d", len(pos), len(models))
	}
	for _, m := range r.Models {
		if m.Skip != "" {
			continue
		}
		for _, d := range r.deps(m) {
			if pos[d] >= pos[m.Endpoint] {
				t.Errorf("%s comes before its dependency %s", m.Endpoint, d)
			}
		}
		for f := range m.Deferred {
			if _, ok := m.Field(f); !ok {
				t.Errorf("%s: deferred field %s is not a field", m.Endpoint, f)
			}
		}
	}
	for ep := range keys {
		if _, exists := models[ep]; !exists && version == generatedVersion {
			continue
		}
		if r.Model(ep) == nil || r.Model(ep).Skip != "" {
			t.Errorf("key for %s, which is not moved", ep)
		}
	}
	for ep, fs := range genericTargets {
		for f, ts := range fs {
			if fld, ok := r.Model(ep).Field(f); !ok || (fld.Kind != kindGeneric && fld.Kind != kindGenericList) {
				t.Errorf("%s.%s is not a generic field", ep, f)
			}
			for _, tgt := range ts {
				if tgt != "*" && r.Model(tgt) == nil {
					t.Errorf("%s.%s: unknown target %s", ep, f, tgt)
				}
			}
		}
	}
}

// Every generic field must name its targets, or the order would not see them.
func TestGenericFieldsHaveTargets(t *testing.T) {
	r, _ := NewRegistry(generatedVersion)
	for _, m := range r.Models {
		if m.Skip != "" {
			continue
		}
		for _, f := range m.Fields {
			if (f.Kind == kindGeneric || f.Kind == kindGenericList) && genericTargets[m.Endpoint][f.Name] == nil {
				t.Errorf("%s.%s has no targets", m.Endpoint, f.Name)
			}
		}
	}
}
