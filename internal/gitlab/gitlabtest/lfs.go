package gitlabtest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// AddLFS stores data in p's LFS store and returns the pointer file naming it.
func (s *Server) AddLFS(p *Project, data []byte) string {
	sum := sha256.Sum256(data)
	oid := hex.EncodeToString(sum[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.LFS == nil {
		p.LFS = map[string][]byte{}
	}
	p.LFS[oid] = data
	return fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(data))
}

// LFSObject is the content of oid in p's LFS store, nil when it is not there.
func (s *Server) LFSObject(p *Project, oid string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return p.LFS[oid]
}

// serveLFS answers the LFS batch API and the transfers it hands out, at
// <project>.git/info/lfs/objects/batch and /lfs-store/<project>/<oid>.
func (s *Server) serveLFS(w http.ResponseWriter, r *http.Request) bool {
	if full, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/"), ".git/info/lfs/objects/batch"); ok {
		s.lfsBatch(w, r, full)
		return true
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/lfs-store/")
	if !ok {
		return false
	}
	i := strings.LastIndex(rest, "/")
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.byPath(rest[:i])
	if p == nil {
		notFound(w, "Project")
		return true
	}
	oid := rest[i+1:]
	switch r.Method {
	case http.MethodGet:
		data, ok := p.LFS[oid]
		if !ok {
			notFound(w, "Object")
			return true
		}
		_, _ = w.Write(data)
	case http.MethodPut:
		data, _ := io.ReadAll(r.Body)
		if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != oid {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "oid mismatch"})
			return true
		}
		if p.LFS == nil {
			p.LFS = map[string][]byte{}
		}
		p.LFS[oid] = data
		w.WriteHeader(http.StatusOK)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"message": "405"})
	}
	return true
}

func (s *Server) lfsBatch(w http.ResponseWriter, r *http.Request, full string) {
	var req struct {
		Operation string `json:"operation"`
		Objects   []struct {
			OID  string `json:"oid"`
			Size int64  `json:"size"`
		} `json:"objects"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": err.Error()})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Requests["LFS "+req.Operation]++
	p := s.byPath(full)
	if p == nil {
		notFound(w, "Project")
		return
	}
	var out []map[string]any
	for _, o := range req.Objects {
		obj := map[string]any{"oid": o.OID, "size": o.Size}
		href := fmt.Sprintf("%s/lfs-store/%s/%s", s.URL, full, o.OID)
		_, have := p.LFS[o.OID]
		switch {
		case req.Operation == "download" && have:
			obj["actions"] = map[string]any{"download": map[string]any{"href": href, "header": map[string]string{"Authorization": r.Header.Get("Authorization")}}}
		case req.Operation == "download":
			obj["error"] = map[string]any{"code": 404, "message": "Object does not exist on the server"}
		case req.Operation == "upload" && !have:
			obj["actions"] = map[string]any{"upload": map[string]any{"href": href, "header": map[string]string{"Authorization": r.Header.Get("Authorization")}}}
		}
		out = append(out, obj)
	}
	w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(map[string]any{"transfer": "basic", "objects": out})
	_, _ = w.Write(buf.Bytes())
}
