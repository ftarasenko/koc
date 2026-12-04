package netboxtest

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ftarasenko/koc/internal/netbox"
)

func TestPagingAndWrites(t *testing.T) {
	s := New(t, "4.3.5")
	site := s.Add("dcim/sites", netbox.Object{"name": "s1"})
	if site["display"] != "s1" || Ref(site)["url"] != s.URL+"/api/dcim/sites/1/" {
		t.Fatalf("site %v", site)
	}
	get := func(path string) *http.Response {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL+path, nil)
		req.Header.Set("Authorization", "Token "+s.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	var page struct {
		Count int     `json:"count"`
		Next  *string `json:"next"`
	}
	s.Add("dcim/sites", netbox.Object{"name": "s2"})
	resp := get("/api/dcim/sites/?limit=1")
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if page.Count != 2 || page.Next == nil {
		t.Errorf("page %+v; want count 2 and a next link", page)
	}
	post := func(body string) (int, map[string]any) {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+"/api/dcim/devices/", strings.NewReader(body))
		req.Header.Set("Authorization", "Token "+s.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	dt := s.Add("dcim/device-types", netbox.Object{"model": "T"})
	s.Add("dcim/interface-templates", netbox.Object{"name": "eth0", "device_type": Ref(dt)})
	if code, out := post(`{"name": "d1", "site": 1, "device_type": 1}`); code != http.StatusCreated || out["site"].(map[string]any)["display"] != "s1" {
		t.Errorf("POST: %d %v", code, out)
	}
	if ifs := s.Objects("dcim/interfaces"); len(ifs) != 1 || ifs[0]["name"] != "eth0" {
		t.Errorf("components from the template: %v", ifs)
	}
	if code, out := post(`{"name": "d2", "site": 9}`); code != http.StatusBadRequest || out["site"] == nil {
		t.Errorf("unknown site: %d %v", code, out)
	}
}
