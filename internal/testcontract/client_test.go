package testcontract

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestCreateRegistersCleanup(t *testing.T) {
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			if r.URL.Path != "/api/items/1/" {
				t.Error("wrong cleanup path")
			}
			deleted.Store(true)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":1,"name":"fixture"}`))
	}))
	defer server.Close()
	c := &Client{URL: server.URL, HTTP: server.Client(), Header: "Authorization"}
	t.Run("fixture", func(t *testing.T) {
		obj := c.Create(t, "/api/items/", map[string]any{"name": "fixture"}, 204)
		if ID(obj["id"]) != "1" {
			t.Fatal("wrong created identifier")
		}
		if deleted.Load() {
			t.Fatal("fixture deleted before its assertions")
		}
	})
	if !deleted.Load() {
		t.Fatal("fixture cleanup was not registered")
	}
}
