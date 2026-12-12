package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

func scheduleTimezone(s Schedule) string {
	if s.CronTimezone == "" {
		return "UTC"
	}
	return s.CronTimezone
}

func scheduleVariables(s Schedule) map[string]ScheduleVariable {
	out := make(map[string]ScheduleVariable, len(s.Variables))
	for _, v := range s.Variables {
		if v.VariableType == "" {
			v.VariableType = "env_var"
		}
		out[v.Key] = v
	}
	return out
}

// SameSchedule compares timezone, desired activation and source variables;
// destination-only variables are preserved.
func SameSchedule(src, dst Schedule, active bool) bool {
	if scheduleTimezone(src) != scheduleTimezone(dst) || dst.Active != active || !sameScheduleInputs(src, dst) {
		return false
	}
	have := scheduleVariables(dst)
	for key, v := range scheduleVariables(src) {
		if d, ok := have[key]; !ok || d != v {
			return false
		}
	}
	return true
}

// UpdateSchedule completes a matching schedule, including partially copied variables.
func (c *Client) UpdateSchedule(ctx context.Context, pid int, src, dst Schedule, active bool) error {
	if dst.Active && !SameSchedule(src, dst, active) {
		if _, err := c.do(ctx, http.MethodPut, projectPath(pid, "pipeline_schedules/"+strconv.Itoa(dst.ID)), map[string]any{"active": false}, nil); err != nil {
			return err
		}
		dst.Active = false
	}
	if err := c.syncScheduleVariables(ctx, pid, dst.ID, src, dst); err != nil {
		return err
	}
	if scheduleTimezone(src) == scheduleTimezone(dst) && dst.Active == active && sameScheduleInputs(src, dst) {
		return nil
	}
	body := map[string]any{"cron_timezone": scheduleTimezone(src), "active": active}
	if inputs := scheduleInputChanges(src, dst); len(inputs) > 0 {
		body["inputs"] = inputs
	}
	_, err := c.do(ctx, http.MethodPut, projectPath(pid, "pipeline_schedules/"+strconv.Itoa(dst.ID)), body, nil)
	return err
}

func (c *Client) syncScheduleVariables(ctx context.Context, pid, sid int, src, dst Schedule) error {
	have := scheduleVariables(dst)
	for _, v := range src.Variables {
		method := http.MethodPost
		path := projectPath(pid, "pipeline_schedules/"+strconv.Itoa(sid)+"/variables")
		if d, exists := have[v.Key]; exists {
			want := v
			if want.VariableType == "" {
				want.VariableType = "env_var"
			}
			if d == want {
				continue
			}
			method = http.MethodPut
			path += "/" + url.PathEscape(v.Key)
		}
		body := map[string]any{"key": v.Key, "value": v.Value}
		if v.VariableType != "" {
			body["variable_type"] = v.VariableType
		} else {
			body["variable_type"] = "env_var"
		}
		if _, err := c.do(ctx, method, path, body, nil); err != nil {
			return fmt.Errorf("schedule %q variable %s: %w", src.Description, v.Key, err)
		}
	}
	return nil
}

func sameScheduleInputs(src, dst Schedule) bool {
	if len(src.Inputs) != len(dst.Inputs) {
		return false
	}
	have := make(map[string]json.RawMessage, len(dst.Inputs))
	for _, input := range dst.Inputs {
		have[input.Name] = input.Value
	}
	for _, input := range src.Inputs {
		got, ok := have[input.Name]
		if !ok {
			return false
		}
		var a, b bytes.Buffer
		if json.Compact(&a, input.Value) != nil || json.Compact(&b, got) != nil || !bytes.Equal(a.Bytes(), b.Bytes()) {
			return false
		}
	}
	return true
}

func scheduleInputChanges(src, dst Schedule) []map[string]any {
	changes := make([]map[string]any, 0, len(src.Inputs)+len(dst.Inputs))
	names := make(map[string]bool, len(src.Inputs))
	for _, input := range src.Inputs {
		names[input.Name] = true
		changes = append(changes, map[string]any{"name": input.Name, "value": input.Value})
	}
	for _, input := range dst.Inputs {
		if !names[input.Name] {
			changes = append(changes, map[string]any{"name": input.Name, "destroy": true})
		}
	}
	return changes
}
