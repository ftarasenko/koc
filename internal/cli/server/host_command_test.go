package server

import (
	"bytes"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	th "github.com/gophercloud/gophercloud/v2/testhelper"

	"github.com/ftarasenko/koc/internal/auth"
	"github.com/ftarasenko/koc/internal/output"
)

// runHostCommand exercises the command with a local Keystone catalog and Nova.
func runHostCommand(t *testing.T, cloud th.FakeServer, args ...string) (string, error) {
	t.Helper()
	base := cloud.Endpoint()
	cloud.Mux.Handle("/v2.1/", http.StripPrefix("/v2.1", cloud.Mux))
	cloud.Mux.HandleFunc("POST /v3/auth/tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Subject-Token", "tok")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":{"expires_at":"2099-01-01T00:00:00Z","catalog":[
			{"type":"compute","endpoints":[{"interface":"public","url":"` + base + `v2.1"}]},
			{"type":"identity","endpoints":[{"interface":"public","url":"` + base + `v3/"}]}
		]}}`))
	})
	a := &auth.Options{AuthURL: base + "v3", Username: "admin", Password: "pw", UserDomainName: "Default", ComputeAPIVersion: "2"}
	cmd := newComputeHostCommand(a, &output.Options{Format: output.FormatTable})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage = true
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(t.Context())
	return out.String(), err
}

func TestHostSelection(t *testing.T) {
	for verb, state := range map[string]string{"evacuate": "down", "drain": "up"} {
		t.Run(verb, func(t *testing.T) {
			cloud := th.SetupHTTP()
			defer cloud.Teardown()
			serveComputeService(cloud, state)
			cloud.Mux.HandleFunc("GET /v3/projects", func(w http.ResponseWriter, r *http.Request) {
				th.CheckEquals(t, "ops", r.URL.Query().Get("name"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"projects":[{"name":"ops","id":"p1"}]}`))
			})
			cloud.Mux.HandleFunc("GET /servers/detail", func(w http.ResponseWriter, r *http.Request) {
				th.TestHeader(t, r, "OpenStack-API-Version", "compute 2.1")
				for k, want := range map[string]string{"host": "cmp-1", "all_tenants": "true", "name": "web|api", "status": "ACTIVE", "tenant_id": "p1"} {
					th.CheckEquals(t, want, r.URL.Query().Get(k))
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"servers":[
					{"id":"` + idWeb1 + `","name":"web-1","status":"ACTIVE","tenant_id":"p1","OS-EXT-SRV-ATTR:host":"cmp-1"},
					{"id":"` + idWeb2 + `","name":"api-2","status":"ACTIVE","tenant_id":"p1","OS-EXT-SRV-ATTR:host":"cmp-1"}]}`))
			})
			cloud.Mux.HandleFunc("POST /servers/", func(_ http.ResponseWriter, r *http.Request) {
				t.Errorf("dry run posted to %s", r.URL)
			})
			out, err := runHostCommand(t, cloud, verb, "cmp-1", "--name", "web|api", "--status", "ACTIVE", "--project", "ops", "--max-servers", "1", "--dry-run")
			if err != nil || !strings.Contains(out, "planned") || !strings.Contains(out, "deferred") {
				t.Fatalf("filtered plan: %v\n%s", err, out)
			}
		})
	}
}

func TestHostEmptySelection(t *testing.T) {
	for _, flag := range []string{"--name", "--project", "--status"} {
		t.Run(flag, func(t *testing.T) {
			cloud := th.SetupHTTP()
			defer cloud.Teardown()
			serveComputeService(cloud, "down")
			serveServers(cloud, hostServersBody, nil)
			_, err := runHostCommand(t, cloud, "evacuate", "cmp-1", flag, "", "--dry-run")
			if err == nil || !strings.Contains(err.Error(), flag) {
				t.Errorf("empty %s must not select the whole host: %v", flag, err)
			}
		})
	}
	t.Run("no matches", func(t *testing.T) {
		cloud := th.SetupHTTP()
		defer cloud.Teardown()
		serveComputeService(cloud, "down")
		serveServers(cloud, noServersBody, nil)
		out, err := runHostCommand(t, cloud, "evacuate", "cmp-1", "--name", "absent")
		if err != nil || !strings.Contains(out, "no matching servers") {
			t.Errorf("no matches: %v\n%s", err, out)
		}
	})
}

// An ACTIVE server on Nova 2.95+ needs exactly one start after leaving
// the source. The SHUTOFF and ERROR servers must never receive os-start.
func TestHostRestorePowerState(t *testing.T) {
	cloud := th.SetupHTTP()
	defer cloud.Teardown()
	serveComputeService(cloud, "down")
	serveServers(cloud, hostServersBody, nil)
	for _, id := range []string{idWeb1, idDB1, idCache} {
		var step atomic.Int32
		cloud.Mux.HandleFunc("POST /servers/"+id+"/action", func(w http.ResponseWriter, r *http.Request) {
			th.TestHeader(t, r, "OpenStack-API-Version", "compute latest")
			switch n := step.Add(1); {
			case n == 1:
				th.TestJSONRequest(t, r, `{"evacuate":{}}`)
				w.WriteHeader(http.StatusOK)
			case id == idWeb1 && n == 3:
				th.TestJSONRequest(t, r, `{"os-start":null}`)
				w.WriteHeader(http.StatusAccepted)
			default:
				t.Errorf("unexpected action on %s at step %d", id, n)
				w.WriteHeader(http.StatusConflict)
			}
		})
		cloud.Mux.HandleFunc("GET /servers/"+id, func(w http.ResponseWriter, _ *http.Request) {
			status := "SHUTOFF"
			switch n := step.Add(1); {
			case n == 2:
			case id == idWeb1 && n == 4:
				status = "ACTIVE"
			default:
				t.Errorf("unexpected poll of %s at step %d", id, n)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"server":{"id":"` + id + `","status":"` + status + `","OS-EXT-SRV-ATTR:host":"cmp-2","OS-EXT-STS:task_state":null}}`))
		})
	}
	out, err := runHostCommand(t, cloud, "evacuate", "cmp-1", "--restore-power-state", "--parallel", "3", "--wait-timeout", "1s")
	if err != nil || !strings.Contains(out, "started") || strings.Count(out, "status SHUTOFF") < 2 || !strings.Contains(out, "3 completed") {
		t.Fatalf("restore: %v\n%s", err, out)
	}
}

func TestHostRestorationOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, arrival, final, want string
		start, fail                bool
	}{
		{"Nova restored power", "ACTIVE", "", "status ACTIVE", false, false},
		{"evacuation failed", "ERROR", "", "ERROR", false, true},
		{"start refused", "SHUTOFF", "", "start failed: 409 Conflict: locked", true, true},
		{"start never completes", "SHUTOFF", "SHUTOFF", "deadline exceeded", true, true},
		{"start failed asynchronously", "SHUTOFF", "ERROR", "could not verify ACTIVE", true, true},
		{"never left source", "SHUTOFF", "", "deadline exceeded", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := th.SetupHTTP()
			defer cloud.Teardown()
			serveComputeService(cloud, "down")
			serveServers(cloud, migrateOnlyBody, nil)
			var posts atomic.Int32
			cloud.Mux.HandleFunc("POST /servers/"+idWeb1+"/action", func(w http.ResponseWriter, r *http.Request) {
				if posts.Add(1) == 1 {
					th.TestJSONRequest(t, r, `{"evacuate":{}}`)
					w.WriteHeader(http.StatusOK)
					return
				}
				th.TestJSONRequest(t, r, `{"os-start":null}`)
				if tc.final == "" {
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"conflictingRequest":{"message":"locked"}}`))
					return
				}
				w.WriteHeader(http.StatusAccepted)
			})
			cloud.Mux.HandleFunc("GET /servers/"+idWeb1, func(w http.ResponseWriter, _ *http.Request) {
				status, host := tc.arrival, "cmp-2"
				if tc.name == "never left source" {
					host = "cmp-1"
				}
				if posts.Load() > 1 {
					status = tc.final
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"server":{"status":"` + status + `","OS-EXT-SRV-ATTR:host":"` + host + `"}}`))
			})
			out, err := runHostCommand(t, cloud, "evacuate", "cmp-1", "--restore-power-state", "--wait-timeout", "500ms")
			wantPosts := int32(1)
			if tc.start {
				wantPosts++
			}
			if posts.Load() != wantPosts || (err != nil) != tc.fail || !strings.Contains(out, tc.want) {
				t.Errorf("posts=%d, err=%v, want %q\n%s", posts.Load(), err, tc.want, out)
			}
		})
	}
}

func TestHostRefusesUnexpectedSelection(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		args       []string
	}{
		{"hidden source", strings.ReplaceAll(migrateOnlyBody, "cmp-1", ""), []string{"--restore-power-state", "--dry-run"}},
		{"wrong host", strings.ReplaceAll(migrateOnlyBody, "cmp-1", "cmp-2"), []string{"--name", "web"}},
		{"wrong project", migrateOnlyBody, []string{"--project", "123456781234123412341234567890ab"}},
		{"wrong status", migrateOnlyBody, []string{"--status", "SHUTOFF"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := th.SetupHTTP()
			defer cloud.Teardown()
			serveComputeService(cloud, "down")
			serveServers(cloud, tc.body, nil)
			rec := newActionRecorder(t, cloud, http.StatusOK, idWeb1)
			_, err := runHostCommand(t, cloud, append([]string{"evacuate", "cmp-1"}, tc.args...)...)
			if err == nil || !strings.Contains(err.Error(), idWeb1) || rec.count() != 0 {
				t.Errorf("unexpected selection: %v, posted %d actions", err, rec.count())
			}
		})
	}
}

func TestHostRestorationPreview(t *testing.T) {
	cloud := th.SetupHTTP()
	defer cloud.Teardown()
	serveComputeService(cloud, "down")
	serveServers(cloud, hostServersBody, nil)
	cloud.Mux.HandleFunc("/servers/", func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request during preview: %s %s", r.Method, r.URL)
	})
	out, err := runHostCommand(t, cloud, "evacuate", "cmp-1", "--restore-power-state", "--dry-run")
	if err != nil || strings.Count(out, "start if SHUTOFF") != 1 || !strings.Contains(out, "3 of 4") {
		t.Fatalf("restore preview: %v\n%s", err, out)
	}
}
