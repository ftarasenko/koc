package gitlab

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUpdateProtectionUsesDestinationRecordIDs(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"name":"release/*","push_access_levels":[{"id":8,"access_level":30}]}`))
			return
		}
		if r.Method != http.MethodPatch {
			t.Errorf("method=%s", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	c, err := New(Config{URL: server.URL, Token: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	old := ProtectedBranch{Name: "release/*", PushAccessLevels: []AccessLevel{{ID: 7, AccessLevel: 40}}}
	want := old
	want.PushAccessLevels = []AccessLevel{{ID: 99, AccessLevel: 30}}
	if err := c.UpdateProtection(t.Context(), 1, want, old); err != nil {
		t.Fatal(err)
	}
	changes, ok := body["allowed_to_push"].([]any)
	if !ok || len(changes) != 2 {
		t.Fatalf("body=%v", body)
	}
	remove, _ := changes[0].(map[string]any)
	add, _ := changes[1].(map[string]any)
	if remove["id"] != float64(7) || remove["_destroy"] != true || add["access_level"] != float64(30) {
		t.Fatalf("changes=%v", changes)
	}
	if _, ok := add["id"]; ok {
		t.Fatal("source permission record ID leaked")
	}
	equivalent := old
	equivalent.PushAccessLevels = []AccessLevel{{ID: 999, AccessLevel: 40}}
	if ProtectionLevels(old.PushAccessLevels)[0] != ProtectionLevels(equivalent.PushAccessLevels)[0] {
		t.Fatal("record IDs affect semantic comparison")
	}
}

func TestUpdateProtectionDetectsIgnoredPatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"name":"main","push_access_levels":[{"id":7,"access_level":40}]}`))
	}))
	defer server.Close()
	c, err := New(Config{URL: server.URL, Token: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	old := ProtectedBranch{Name: "main", PushAccessLevels: []AccessLevel{{ID: 7, AccessLevel: 40}}}
	want := old
	want.PushAccessLevels = []AccessLevel{{AccessLevel: 30}}
	if err := c.UpdateProtection(t.Context(), 1, want, old); err == nil {
		t.Fatal("ignored patch reported success")
	}
}
