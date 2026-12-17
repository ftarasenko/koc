package gitlab

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestVariableBodyClearsAbsentDescription(t *testing.T) {
	if got, ok := variableBody(Variable{Key: "X"}, "v")["description"]; !ok || got != "" {
		t.Fatalf("description=%v present=%t", got, ok)
	}
}
func TestProtectTagRefusesIdentity(t *testing.T) {
	id := 2
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) }))
	defer srv.Close()
	c, err := New(Config{URL: srv.URL, Token: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ProtectTag(context.Background(), 1, ProtectedTag{Name: "v*", CreateAccessLevels: []AccessLevel{{UserID: &id}}}); err == nil {
		t.Fatal("identity accepted")
	}
}
func TestScheduleInputsAreReadComparedAndWritten(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path == "/api/v4/projects/1/pipeline_schedules" {
			_, _ = w.Write([]byte(`[{"id":9,"cron_timezone":"UTC"}]`))
		} else {
			_, _ = w.Write([]byte(`{"id":9,"inputs":[{"name":"count","value":9007199254740993},{"name":"flags","value":[true,"x"]}]}`))
		}
	}))
	defer srv.Close()
	c, err := New(Config{URL: srv.URL, Token: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	list, err := c.Schedules(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(list[0])
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(encoded, &raw)
	if string(raw["inputs"]) != `[{"name":"count","value":9007199254740993},{"name":"flags","value":[true,"x"]}]` {
		t.Fatalf("inputs=%s", raw["inputs"])
	}
	dst := list[0]
	dst.Inputs = nil
	if SameSchedule(list[0], dst, false) {
		t.Fatal("missing inputs compare equal")
	}
	if err := c.UpdateSchedule(context.Background(), 1, list[0], dst, false); err != nil {
		t.Fatal(err)
	}
	if body["inputs"] == nil {
		t.Fatalf("update body=%v", body)
	}
}
