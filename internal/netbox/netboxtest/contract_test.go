package netboxtest_test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/ftarasenko/koc/internal/netbox/netboxtest"
	"github.com/ftarasenko/koc/internal/testcontract"
)

func TestContract(t *testing.T) {
	fake := netboxtest.New(t, "4.3.5")
	c := testcontract.New(t, "NETBOXTEST", fake.URL, fake.Token, "Authorization", "Token ")
	setContractScheme(c)
	name := testcontract.Name()
	data := map[string]any{"id": "literal", "url": "https://example.com/api/dcim/sites/42/", "value": "literal", "order": []any{"b", "a"}}
	context := c.Create(t, "/api/extras/config-contexts/", map[string]any{"name": name, "data": data, "weight": 100, "is_active": false}, 204)
	path := "/api/extras/config-contexts/" + testcontract.ID(context["id"]) + "/"
	if !reflect.DeepEqual(context["data"], data) {
		t.Fatal("free-form JSON changed")
	}
	got := c.Request(t, "GET", path, nil, 200)
	if !reflect.DeepEqual(got["data"], data) {
		t.Fatal("read changed free-form JSON")
	}
	region := c.Create(t, "/api/dcim/regions/", map[string]any{"name": name, "slug": name}, 204)
	site := c.Create(t, "/api/dcim/sites/", map[string]any{"name": name, "slug": name, "status": "active", "region": region["id"]}, 204)
	nested, ok := site["region"].(map[string]any)
	if !ok || nested["id"] != region["id"] {
		t.Fatal("relation did not return the referenced object")
	}
	sitePath := "/api/dcim/sites/" + testcontract.ID(site["id"]) + "/"
	_ = c.Create(t, "/api/dcim/sites/", map[string]any{"name": name + "-child", "slug": name + "-child", "status": "active"}, 204)
	page := c.Request(t, "GET", "/api/dcim/sites/?limit=1", nil, 200)
	rows, ok := page["results"].([]any)
	if !ok || len(rows) != 1 || page["next"] == nil {
		t.Fatal("pagination contract changed")
	}
	c.Request(t, "GET", "/api/dcim/sites/2147483647/", nil, 404)
	changed := c.Request(t, "PATCH", sitePath, map[string]any{"description": "updated"}, 200)
	if changed["description"] != "updated" {
		t.Fatal("patch was not persisted")
	}
}

func setContractScheme(c *testcontract.Client) {
	if strings.HasPrefix(c.Token, "nbt_") {
		c.Scheme = "Bearer "
	}
}

func TestContractUsesResolvedV2Token(t *testing.T) {
	t.Setenv("NETBOXTEST_URL", "https://example.com")
	t.Setenv("NETBOXTEST_TOKEN", "nbt_test")
	c := testcontract.New(t, "NETBOXTEST", "https://fake.example.com", "legacy", "Authorization", "Token ")
	setContractScheme(c)
	if c.Scheme != "Bearer " {
		t.Fatalf("scheme = %q", c.Scheme)
	}
}

func TestContractETagByVersion(t *testing.T) {
	for _, version := range []string{"4.3.5", "4.6.0"} {
		t.Run(version, func(t *testing.T) {
			fake := netboxtest.New(t, version)
			fake.Add("dcim/sites", map[string]any{"name": "site", "slug": "site"})
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fake.URL+"/api/dcim/sites/1/", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Token "+fake.Token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK || (resp.Header.Get("ETag") != "") != strings.HasPrefix(version, "4.6.") {
				t.Fatalf("status=%d ETag=%q", resp.StatusCode, resp.Header.Get("ETag"))
			}
		})
	}
}
