package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"
)

func TestMissingLFSUsesReadOnlyDownloadBatch(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Operation string `json:"operation"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Operation != "download" {
			t.Errorf("inspection operation=%q, want download", req.Operation)
		}
		_, _ = fmt.Fprint(w, `{"objects":[{"oid":"present","size":3,"actions":{"download":{"href":"https://example.com/object?signature=secret"}}},{"oid":"missing","size":4,"error":{"code":404,"message":"not found"}}]}`)
	})
	want := []LFSObject{{OID: "missing", Size: 4}}
	got, err := MissingLFS(context.Background(), c, c.URL()+"/repo.git", []LFSObject{{OID: "present", Size: 3}, want[0]})
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("missing=%v, err=%v", got, err)
	}
}

func TestMissingLFSRejectsIncompleteBatch(t *testing.T) {
	for _, response := range []string{
		`{"objects":[]}`,
		`{"objects":[{"oid":"wanted","size":3}]}`,
		`{"objects":[{"oid":"other","size":3,"error":{"code":404}}]}`,
		`{"objects":[{"oid":"wanted","size":4,"error":{"code":404}}]}`,
		`{"objects":[{"oid":"wanted","size":3,"error":{"code":403}}]}`,
	} {
		t.Run(response, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, response) })
			_, err := MissingLFS(context.Background(), c, c.URL()+"/repo.git", []LFSObject{{OID: "wanted", Size: 3}})
			if err == nil {
				t.Fatal("invalid inspection response accepted")
			}
		})
	}
}

func TestCopyLFSRejectsIncompleteBatches(t *testing.T) {
	for _, missing := range []string{"download", "upload"} {
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Operation string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body.Operation == missing {
				_, _ = fmt.Fprint(w, `{"objects":[]}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"objects":[{"oid":"wanted","size":3,"actions":{"download":{"href":"https://example.com/object"}}}]}`)
		})
		if err := CopyLFS(t.Context(), c, c, c.URL()+"/src.git", c.URL()+"/dst.git", []LFSObject{{OID: "wanted", Size: 3}}, t.TempDir()); err == nil {
			t.Errorf("accepted missing %s", missing)
		}
	}
}
