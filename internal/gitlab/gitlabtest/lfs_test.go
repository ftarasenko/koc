package gitlabtest_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab/gitlabtest"
)

func TestLFSBatchAndTransfer(t *testing.T) {
	s := gitlabtest.New(t, "18.2.8")
	s.AddNamespace("group")
	p := s.AddProject("group", "repo", nil)
	ptr := s.AddLFS(p, []byte("payload"))
	oid := strings.TrimPrefix(strings.Split(ptr, "\n")[1], "oid sha256:")

	batch := func(op string) map[string]any {
		body, _ := json.Marshal(map[string]any{"operation": op, "objects": []map[string]any{{"oid": oid, "size": 7}}})
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, s.URL+"/group/repo.git/info/lfs/objects/batch", bytes.NewReader(body))
		req.SetBasicAuth("oauth2", s.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out struct{ Objects []map[string]any }
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Objects) != 1 {
			t.Fatalf("batch %s: %v %v", op, err, out)
		}
		return out.Objects[0]
	}
	if _, ok := batch("upload")["actions"]; ok {
		t.Error("upload offered for an object the store holds")
	}
	dl, _ := batch("download")["actions"].(map[string]any)["download"].(map[string]any)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, dl["href"].(string), nil)
	req.SetBasicAuth("oauth2", s.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got, _ := io.ReadAll(resp.Body); string(got) != "payload" {
		t.Errorf("download: %q", got)
	}
}
