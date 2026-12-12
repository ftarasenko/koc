package netbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ftarasenko/koc/internal/netbox"
	"github.com/ftarasenko/koc/internal/netbox/netboxtest"
)

func client(t *testing.T, url, token string) *netbox.Client {
	t.Helper()
	c, err := netbox.New(netbox.Config{URL: url, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestListPages(t *testing.T) {
	s := netboxtest.New(t, "4.3.5")
	for range 1001 {
		s.Add("dcim/sites", netbox.Object{"name": "s"})
	}
	got, err := client(t, s.URL, s.Token).List(context.Background(), "dcim/sites", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1001 || got[1000]["id"] != json.Number("1001") {
		t.Fatalf("read %d objects", len(got))
	}
	if s.Requests[http.MethodGet] != 2 {
		t.Errorf("%d requests; want 2 pages", s.Requests[http.MethodGet])
	}
}

func TestBadToken(t *testing.T) {
	s := netboxtest.New(t, "4.3.5")
	_, err := client(t, s.URL, "wrong").Status(context.Background())
	var ae *netbox.APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusForbidden || ae.Message != "Invalid token" {
		t.Fatalf("err = %v; want 403 Invalid token", err)
	}
}

func TestAuthorizationScheme(t *testing.T) {
	var got atomic.Value
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.Header.Get("Authorization"))
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"netbox-version":"4.6.0"}`))
	}))
	t.Cleanup(srv.Close)
	for token, want := range map[string]string{"0123abcd": "Token 0123abcd", "nbt_key.secret": "Bearer nbt_key.secret"} {
		calls.Store(0)
		st, err := client(t, srv.URL, token).Status(context.Background())
		if err != nil || st.Version != "4.6.0" {
			t.Fatalf("Status: %v %v", st, err)
		}
		if got.Load() != want {
			t.Errorf("Authorization %q; want %q", got.Load(), want)
		}
		if calls.Load() != 2 {
			t.Errorf("%d calls; want a retry after 429", calls.Load())
		}
	}
}

func TestEndpointsAndRead(t *testing.T) {
	s := netboxtest.New(t, "4.3.5")
	s.Plugins = []string{"acme"}
	s.Add("users/tokens", netbox.Object{"name": "t"})
	s.Add("dcim/sites", netbox.Object{"name": "s"})
	c := client(t, s.URL, s.Token)
	eps, err := c.Endpoints(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(eps, "plugins/acme") || !slices.Contains(eps, "dcim/sites") {
		t.Errorf("endpoints %v", eps)
	}
	reg, err := netbox.NewRegistry("4.3")
	if err != nil {
		t.Fatal(err)
	}
	snap, counts, err := netbox.Read(context.Background(), c, reg)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap["dcim/sites"]) != 1 || counts["users/tokens"] != 1 {
		t.Errorf("sites %d, token count %d", len(snap["dcim/sites"]), counts["users/tokens"])
	}
	if _, read := snap["users/tokens"]; read {
		t.Error("tokens were read; they must only be counted")
	}
}

func TestAttachmentPartialUpdatesCarryParent(t *testing.T) {
	s := netboxtest.New(t, "4.3.5")
	c := client(t, s.URL, s.Token)
	site := s.Add("dcim/sites", netbox.Object{"name": "example"})
	a := s.Add("extras/image-attachments", netbox.Object{"name": "photo", "object_type": "dcim.site", "object_id": site["id"], "image": s.URL + "/media/old.png"})
	id := fmt.Sprint(a["id"])
	if _, err := c.Update(t.Context(), "extras/image-attachments", id, netbox.Object{"name": "renamed"}); err != nil {
		t.Errorf("metadata: %v", err)
	}
	if _, err := c.UploadFiles(t.Context(), "extras/image-attachments", id, map[string]netbox.File{"image": {Name: "new.png", Data: []byte("new")}}); err != nil {
		t.Errorf("file: %v", err)
	}
	got := s.Objects("extras/image-attachments")[0]
	if got["name"] != "renamed" || got["object_type"] != "dcim.site" || fmt.Sprint(got["object_id"]) != fmt.Sprint(site["id"]) {
		t.Errorf("attachment parent or name changed: %v", got)
	}
}

func TestErrorsDoNotDisplayServerSecrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/media/") {
			w.Header().Set("Location", "/login/?token=location-secret")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"detail":"server-secret"}`))
	}))
	defer srv.Close()
	c := client(t, srv.URL, "synthetic")
	_, err := c.Status(context.Background())
	if err == nil || strings.Contains(err.Error(), "server-secret") {
		t.Errorf("API error exposes response: %v", err)
	}
	_, err = c.Download(context.Background(), srv.URL+"/media/test?token=query-secret")
	if err == nil || strings.Contains(err.Error(), "location-secret") {
		t.Errorf("media redirect exposes location: %v", err)
	}
	srv.Close()
	_, err = c.Download(context.Background(), srv.URL+"/media/test?token=query-secret")
	if err == nil || strings.Contains(err.Error(), "query-secret") {
		t.Errorf("transport exposes query: %v", err)
	}
	var ue *url.Error
	if !errors.As(err, &ue) {
		t.Errorf("transport cause lost: %v", err)
	}
}

func TestInvalidRequestDoesNotDisplayQuery(t *testing.T) {
	c := client(t, "http://127.0.0.1", "synthetic")
	_, err := c.List(context.Background(), "dcim/sites", "token=query-secret\n")
	if err == nil || strings.Contains(err.Error(), "query-secret") {
		t.Fatalf("invalid request exposes query: %v", err)
	}
	var ue *url.Error
	if !errors.As(err, &ue) {
		t.Fatalf("request cause lost: %v", err)
	}
}
