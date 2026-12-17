// Package netboxtest is a fake NetBox REST API for tests: an in-memory store
// served with NetBox's paging (limit/offset, absolute next URLs), token
// check and API root listing. Writes take references as ids, reject unknown
// ones, answer with nested objects, and create a new device's or module's
// components from its type's templates, as NetBox does.
package netboxtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ftarasenko/koc/internal/netbox"
)

// Server is one fake NetBox instance.
type Server struct {
	URL, Token, Version string
	// Plugins are names listed under /api/plugins/ besides installed-plugins.
	Plugins []string

	mu      sync.Mutex
	objects map[string][]netbox.Object
	nextID  map[string]int
	srv     *httptest.Server
	// Requests counts every API request, for asserting that nothing was written.
	Requests map[string]int
	// ObjectCustomFields maps a custom field of type object to its endpoint,
	// so the fake nests its value as NetBox does.
	ObjectCustomFields map[string]string
	// FailWrites makes the next n writes to an endpoint fail with HTTP 500.
	FailWrites map[string]int
	// MediaLoginRequired answers /media/ as NetBox with LOGIN_REQUIRED does
	// a token: a redirect to the login page.
	MediaLoginRequired bool

	reg   *netbox.Registry
	files map[string][]byte
}

// New starts a fake answering as NetBox version; it stops with the test.
func New(t testing.TB, version string) *Server {
	t.Helper()
	v := "4.3"
	if netbox.CheckVersions("4.6", version) == nil {
		v = "4.6"
	}
	reg, err := netbox.NewRegistry(v)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Token: "test-token", Version: version, reg: reg,
		objects: map[string][]netbox.Object{}, nextID: map[string]int{}, Requests: map[string]int{},
		ObjectCustomFields: map[string]string{}, FailWrites: map[string]int{}, files: map[string][]byte{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	s.URL = s.srv.URL
	return s
}

// Add stores obj under endpoint ("dcim/sites"), giving it an id, url and
// display (its name, unless set), and returns it.
func (s *Server) Add(endpoint string, obj netbox.Object) netbox.Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.add(endpoint, obj)
}

func (s *Server) add(endpoint string, obj netbox.Object) netbox.Object {
	s.nextID[endpoint]++
	id := s.nextID[endpoint]
	obj["id"] = json.Number(strconv.Itoa(id))
	obj["last_updated"] = time.Now().UTC().Format(time.RFC3339Nano)
	obj["url"] = fmt.Sprintf("%s/api/%s/%d/", s.URL, endpoint, id)
	if _, ok := obj["display"]; !ok {
		obj["display"] = display(obj)
	}
	s.objects[endpoint] = append(s.objects[endpoint], obj)
	return obj
}

// Ref is obj as NetBox nests it in another object.
func Ref(obj netbox.Object) map[string]any {
	return map[string]any{"id": obj["id"], "url": obj["url"], "display": obj["display"]}
}

// Objects returns the stored objects of endpoint.
func (s *Server) Objects(endpoint string) []netbox.Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.objects[endpoint]
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.Requests[r.Method]++
	s.mu.Unlock()
	if s.MediaLoginRequired && strings.HasPrefix(r.URL.Path, "/media/") {
		http.Redirect(w, r, "/login/", http.StatusFound)
		return
	}
	if r.Header.Get("Authorization") != "Token "+s.Token {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": "Invalid token"})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/media/") {
		s.serveFile(w, r)
		return
	}
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api"), "/")
	parts := strings.Split(path, "/")
	switch {
	case r.Method == http.MethodPost && len(parts) == 2:
		s.create(w, r, path)
	case r.Method == http.MethodPatch && len(parts) == 3:
		s.update(w, r, parts[0]+"/"+parts[1], parts[2])
	case len(parts) == 3 && r.Method == http.MethodDelete:
		s.mu.Lock()
		ep := parts[0] + "/" + parts[1]
		for i, o := range s.objects[ep] {
			if fmt.Sprint(o["id"]) == parts[2] {
				s.objects[ep] = append(s.objects[ep][:i], s.objects[ep][i+1:]...)
				s.mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "Not found."})
	case len(parts) == 3 && r.Method == http.MethodGet:
		s.mu.Lock()
		o := s.find(parts[0]+"/"+parts[1], parts[2])
		s.mu.Unlock()
		if o == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "Not found."})
			return
		}
		if s.reg.Version != "4.3" {
			w.Header().Set("ETag", fmt.Sprintf(`W/"%v"`, o["last_updated"]))
		}
		writeJSON(w, http.StatusOK, o)
	case r.Method != http.MethodGet:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"detail": "Method not allowed."})
	case path == "status":
		writeJSON(w, http.StatusOK, map[string]any{"netbox-version": s.Version, "plugins": map[string]any{}})
	case path == "authentication-check":
		writeJSON(w, http.StatusOK, map[string]any{"id": 1, "username": "admin", "url": s.URL + "/api/users/users/1/"})
	case path == "":
		writeJSON(w, http.StatusOK, s.listing(""))
	case len(parts) == 1:
		writeJSON(w, http.StatusOK, s.listing(parts[0]))
	case len(parts) == 2:
		s.list(w, r, path)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "Not found."})
	}
}

// listing is the API root (app "") or one app's endpoints: every endpoint the
// registry knows, so the source passes the preflight.
func (s *Server) listing(app string) map[string]string {
	reg := s.reg
	out := map[string]string{}
	for _, m := range reg.Models {
		a, ep, _ := strings.Cut(m.Endpoint, "/")
		if app == "" {
			out[a] = s.URL + "/api/" + a + "/"
		} else if a == app {
			out[ep] = s.URL + "/api/" + m.Endpoint + "/"
		}
	}
	if app == "" {
		out["plugins"] = s.URL + "/api/plugins/"
		out["status"] = s.URL + "/api/status/"
	}
	if app == "plugins" {
		out["installed-plugins"] = s.URL + "/api/plugins/installed-plugins/"
		for _, p := range s.Plugins {
			out[p] = s.URL + "/api/plugins/" + p + "/"
		}
	}
	return out
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, endpoint string) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	s.mu.Lock()
	all := append([]netbox.Object(nil), s.objects[endpoint]...)
	s.mu.Unlock()
	end := min(offset+limit, len(all))
	page := []netbox.Object{}
	if offset < len(all) {
		page = all[offset:end]
	}
	var next any
	if end < len(all) {
		next = fmt.Sprintf("%s/api/%s/?limit=%d&offset=%d", s.URL, endpoint, limit, end)
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": len(all), "next": next, "previous": nil, "results": page})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// AddFile serves data at path (such as "/media/image-attachments/a.png").
func (s *Server) AddFile(path string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[path] = data
}

// File returns what is served at path.
func (s *Server) File(path string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.files[path]
}
