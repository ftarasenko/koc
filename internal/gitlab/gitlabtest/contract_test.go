package gitlabtest_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab"
	"github.com/ftarasenko/koc/internal/gitlab/gitlabtest"
	"github.com/ftarasenko/koc/internal/testcontract"
)

func TestContract(t *testing.T) {
	c, fake := newContractClient(t)
	namespace := os.Getenv("GITLABTEST_NAMESPACE")
	if namespace == "" {
		namespace = "contract"
	}
	ns := c.Request(t, "GET", "/api/v4/namespaces/"+url.PathEscape(namespace), nil, 200)
	name := testcontract.Name()
	p := c.Create(t, "/api/v4/projects", map[string]any{"name": name, "path": name, "namespace_id": ns["id"], "initialize_with_readme": true, "visibility": "private"}, 202)
	path := "/api/v4/projects/" + testcontract.ID(p["id"])
	if os.Getenv("GITLABTEST_URL") == "" {
		fake.Commit(fake.Project("contract/"+name), "main", map[string]string{"README.md": "contract"}, "initial")
	}
	variable := map[string]any{"key": "CONTRACT", "value": "synthetic-value", "variable_type": "file", "environment_scope": "*"}
	c.Request(t, "POST", path+"/variables", variable, 201)
	c.Request(t, "PUT", path+"/variables/CONTRACT", map[string]any{"value": "changed", "variable_type": "env_var"}, 200)
	project := c.Request(t, "GET", path, nil, 200)
	ref, _ := project["default_branch"].(string)
	if ref == "" {
		ref = "main"
	}
	schedule := c.Request(t, "POST", path+"/pipeline_schedules", map[string]any{"description": "contract", "ref": ref, "cron": "0 0 1 1 *", "cron_timezone": "UTC", "active": false}, 201)
	sp := path + "/pipeline_schedules/" + testcontract.ID(schedule["id"])
	c.Request(t, "POST", sp+"/variables", map[string]any{"key": "CONTRACT", "value": "synthetic-value", "variable_type": "file"}, 201)
	c.Request(t, "PUT", sp+"/variables/CONTRACT", map[string]any{"value": "changed", "variable_type": "env_var"}, 200)
	got := c.Request(t, "GET", sp, nil, 200)
	vars, ok := got["variables"].([]any)
	if !ok || len(vars) != 1 {
		t.Fatal("schedule detail omitted variables")
	}
	v, ok := vars[0].(map[string]any)
	if !ok || v["value"] != "changed" || v["variable_type"] != "env_var" {
		t.Fatal("schedule variable update was not persisted")
	}
	member := os.Getenv("GITLABTEST_MEMBER")
	if member == "" {
		member = "contract-member"
	}
	client, err := gitlab.New(gitlab.Config{URL: c.URL, Token: c.Token, Insecure: os.Getenv("GITLABTEST_INSECURE") == "true"})
	if err != nil {
		t.Fatal(err)
	}
	user, err := client.UserByUsername(t.Context(), member)
	if err != nil || user == nil {
		t.Fatal("GITLABTEST_MEMBER must identify an existing active user")
	}
	mp := path + "/members/" + testcontract.ID(user.ID)
	c.Request(t, "POST", path+"/members", map[string]any{"user_id": user.ID, "access_level": 30, "expires_at": "2031-02-01"}, 201)
	c.Request(t, "PUT", mp, map[string]any{"access_level": 40, "expires_at": nil}, 200)
	membership := c.Request(t, "GET", mp, nil, 200)
	if membership["expires_at"] != nil || testcontract.ID(membership["access_level"]) != "40" {
		t.Fatal("membership role or expiration contract changed")
	}
	c.Request(t, "GET", "/api/v4/projects/2147483647", nil, 404)
}

func newContractClient(t *testing.T) (*testcontract.Client, *gitlabtest.Server) {
	t.Helper()
	if os.Getenv("GITLABTEST_URL") != "" {
		return testcontract.New(t, "GITLABTEST", "", "", "Authorization", "Bearer "), nil
	}
	fake := gitlabtest.New(t, "18.2.8")
	fake.AddNamespace("contract")
	fake.AddUser("contract-member", "active")
	return testcontract.New(t, "GITLABTEST", fake.URL, fake.Token, "Authorization", "Bearer "), fake
}

func TestLiveContractDoesNotRequireGitBackend(t *testing.T) {
	t.Setenv("GITLABTEST_URL", "https://gitlab.example.com")
	t.Setenv("GITLABTEST_TOKEN", "live-token")
	t.Setenv("GIT_EXEC_PATH", t.TempDir())
	completed := false
	t.Run("configured live", func(t *testing.T) {
		c, _ := newContractClient(t)
		if c.URL != "https://gitlab.example.com" || c.Token != "live-token" {
			t.Fatal("live configuration ignored")
		}
		completed = true
	})
	if !completed {
		t.Fatal("live contract silently skipped without git backend")
	}
}

func TestLiveContractAuthenticatesOAuthTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer oauth-test" {
			http.Error(w, "OAuth bearer token required", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"version":"18.2.8"}`))
	}))
	defer srv.Close()
	t.Setenv("GITLABTEST_URL", srv.URL)
	t.Setenv("GITLABTEST_TOKEN", "oauth-test")
	c, _ := newContractClient(t)
	got := c.Request(t, http.MethodGet, "/api/v4/version", nil, http.StatusOK)
	if got["version"] != "18.2.8" {
		t.Fatal("authenticated contract response missing")
	}
}
