package gitlab

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(Config{URL: srv.URL + "/", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	c.retryWait = time.Millisecond
	return c
}

func TestListAllFollowsNextPage(t *testing.T) {
	var pages []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		pg := r.URL.Query().Get("page")
		pages = append(pages, pg)
		n, _ := strconv.Atoi(pg)
		if n < 3 {
			w.Header().Set("X-Next-Page", strconv.Itoa(n+1))
		}
		_ = json.NewEncoder(w).Encode([]Hook{{ID: n}})
	})
	hooks, err := c.Hooks(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 3 || strings.Join(pages, ",") != "1,2,3" {
		t.Errorf("hooks %v over pages %v", hooks, pages)
	}
}

func TestRetriesRateLimit(t *testing.T) {
	calls := 0
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"version":"19.2.9"}`))
	})
	v, err := c.Version(context.Background())
	if err != nil || v != "19.2.9" || calls != 3 {
		t.Errorf("version %q, err %v after %d calls", v, err, calls)
	}
}

func TestErrors(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/projects/a%2Fb"), strings.HasSuffix(r.URL.RawPath, "/projects/a%2Fb"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"404 Project Not Found"}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":{"key":["(X) has already been taken"]}}`))
		}
	})
	_, err := c.Project(context.Background(), "a/b")
	if !IsNotFound(err) {
		t.Errorf("missing project: %v, want ErrNotFound", err)
	}
	err = c.CreateVariable(context.Background(), 1, Variable{Key: "X"}, "v")
	if !IsStatus(err, http.StatusBadRequest) || strings.Contains(err.Error(), "has already been taken") {
		t.Errorf("duplicate variable: %v", err)
	}
}

func TestRedirectDropsTokenOffOrigin(t *testing.T) {
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"version":"1"}`))
	}))
	t.Cleanup(other.Close)
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(other.URL, "127.0.0.1", "localhost", 1)+"/api/v4/version", http.StatusFound)
	})
	if _, err := c.Version(context.Background()); err != nil {
		t.Fatal(err)
	}
	if leaked != "" {
		t.Errorf("token sent to another host: %q", leaked)
	}
}

func TestRemoteEnvKeepsTokenOutOfArgs(t *testing.T) {
	env, cleanup, err := remoteEnv(Config{Token: "s3cret", CACertPEM: []byte("pem")})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "GIT_CONFIG_KEY_0=http.extraHeader") || !strings.Contains(joined, "http.sslCAInfo") {
		t.Errorf("env %q", joined)
	}
	if strings.Contains(joined, "s3cret") {
		t.Error("token in clear in the environment; want it base64 inside the header")
	}
}

func TestSameKey(t *testing.T) {
	if !SameKey("ssh-ed25519 AAAA one@a", "ssh-ed25519 AAAA two@b") || SameKey("ssh-ed25519 AAAA", "ssh-rsa AAAA") || SameKey("x", "x") {
		t.Error("SameKey compares type and material only")
	}
}

func TestInheritedKeysAccessAndPagination(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v4/admin/ci/variables":
			w.WriteHeader(http.StatusForbidden)
		case "/api/v4/groups/top%2Fchild/variables":
			w.WriteHeader(http.StatusNotFound)
		case "/api/v4/groups/top/variables":
			page := r.URL.Query().Get("page")
			if page == "1" {
				w.Header().Set("X-Next-Page", "2")
			}
			_ = json.NewEncoder(w).Encode([]Variable{{Key: "KEY_" + page, EnvironmentScope: "production"}})
		default:
			t.Errorf("unexpected path %s", r.URL.EscapedPath())
		}
	})
	keys, missing, err := c.InheritedKeys(t.Context(), "top/child")
	if err != nil || len(missing) != 2 || len(keys) != 2 || keys[1].Key != "KEY_2" || keys[1].EnvironmentScope != "production" {
		t.Fatalf("keys=%v inaccessible=%v err=%v", keys, missing, err)
	}
}
