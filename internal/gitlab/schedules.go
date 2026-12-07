package gitlab

import (
	"context"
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
	if scheduleTimezone(src) != scheduleTimezone(dst) || dst.Active != active {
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
	if err := c.syncScheduleVariables(ctx, pid, dst.ID, src, dst); err != nil {
		return err
	}
	if scheduleTimezone(src) == scheduleTimezone(dst) && dst.Active == active {
		return nil
	}
	_, err := c.do(ctx, http.MethodPut, projectPath(pid, "pipeline_schedules/"+strconv.Itoa(dst.ID)),
		map[string]any{"cron_timezone": scheduleTimezone(src), "active": active}, nil)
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
