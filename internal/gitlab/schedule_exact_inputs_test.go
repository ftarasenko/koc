package gitlab

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestScheduleRemovesDestinationOnlyInputs(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(map[bool]string{false: "mixed", true: "empty source"}[empty], func(t *testing.T) {
			src := Schedule{CronTimezone: "UTC"}
			if !empty {
				src.Inputs = []ScheduleInput{{Name: "keep", Value: json.RawMessage(`true`)}}
			}
			dst := src
			dst.ID = 9
			dst.Inputs = append(append([]ScheduleInput(nil), src.Inputs...), ScheduleInput{Name: "obsolete", Value: json.RawMessage(`"old"`)})
			if SameSchedule(src, dst, false) {
				t.Error("destination-only input accepted")
			}
			var body struct {
				Inputs []struct {
					Name    string `json:"name"`
					Destroy bool   `json:"destroy"`
				}
			}
			writes := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writes++
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()
			c, err := New(Config{URL: srv.URL, Token: "synthetic"})
			if err != nil {
				t.Fatal(err)
			}
			if err := c.UpdateSchedule(t.Context(), 1, src, dst, false); err != nil {
				t.Fatal(err)
			}
			if writes != 1 {
				t.Fatalf("writes=%d", writes)
			}
			found := false
			for _, input := range body.Inputs {
				if input.Name == "obsolete" && input.Destroy {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing deletion: %+v", body.Inputs)
			}
		})
	}
}

func TestScheduleVariableFailureLeavesSchedulePaused(t *testing.T) {
	calls := 0
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["active"] != false || r.Method != http.MethodPut {
				t.Error("expected pause before variable write")
			}
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	})
	src := Schedule{Variables: []ScheduleVariable{{Key: "MODE", Value: "new"}}}
	if err := c.UpdateSchedule(t.Context(), 1, src, Schedule{ID: 1, Active: true}, true); err == nil || calls != 2 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
