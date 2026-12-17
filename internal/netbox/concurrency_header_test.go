package netbox

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestConcurrencyHeaderOnlyGuardsPatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.Header.Get("If-Match") != "" {
			t.Error("stale write precondition attached to refresh GET")
		}
		if r.Method == http.MethodPatch && r.Header.Get("If-Match") != "previous" {
			t.Error("PATCH precondition missing")
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c, err := New(Config{URL: srv.URL, Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), ifMatchKey{}, "previous")
	if err := c.do(ctx, http.MethodGet, "dcim/sites/1/", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.do(ctx, http.MethodPatch, "dcim/sites/1/", map[string]any{"name": "new"}, nil); err != nil {
		t.Fatal(err)
	}
}
