package gitlabcli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab"
)

func TestPushReportsRestoreFailure(t *testing.T) {
	bin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("true binary unavailable")
	}
	patches := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`[{"name":"main","allow_force_push":false}]`))
		case http.MethodPatch:
			patches++
			if patches == 2 {
				http.Error(w, "restore denied", http.StatusInternalServerError)
			} else {
				_, _ = w.Write([]byte(`{}`))
			}
		}
	}))
	defer s.Close()
	c, err := gitlab.New(gitlab.Config{URL: s.URL, Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	m := migration{env: migrateEnv{dst: c, git: gitlab.Git{Bin: bin}}, dstProj: &gitlab.Project{ID: 1, HTTPURLToRepo: s.URL + "/group/repo.git"}, mirror: t.TempDir()}
	err = m.push(t.Context(), []gitlab.RefUpdate{{Ref: "refs/heads/main", Force: true, ExpectedSHA: "0123456789012345678901234567890123456789"}})
	if patches != 2 || err == nil || !strings.Contains(err.Error(), "restoring") || !strings.Contains(err.Error(), "allow_force_push=false") {
		t.Fatalf("patches=%d, error=%v", patches, err)
	}
}

func TestReplaceProtectionFailureNeverUnprotects(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(map[bool]string{false: "server error", true: "cancelled"}[cancelled], func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			patches, deletes, posts := 0, 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodDelete:
					deletes++
				case http.MethodPost:
					posts++
				case http.MethodPatch:
					patches++
				}
				if cancelled {
					cancel()
				}
				http.Error(w, "update denied", http.StatusBadRequest)
			}))
			defer server.Close()
			c, err := gitlab.New(gitlab.Config{URL: server.URL, Token: "synthetic"})
			if err != nil {
				t.Fatal(err)
			}
			m := migration{env: migrateEnv{dst: c}, dstProj: &gitlab.Project{ID: 1}, fresh: true}
			old := gitlab.ProtectedBranch{Name: "main", PushAccessLevels: []gitlab.AccessLevel{{AccessLevel: 40}}}
			want := old
			want.AllowForcePush = true
			if err := m.protectBranch(ctx, want, old, true); err == nil {
				t.Fatal("update failure ignored")
			}
			if patches != 1 || deletes != 0 || posts != 0 {
				t.Fatalf("requests: PATCH=%d DELETE=%d POST=%d", patches, deletes, posts)
			}
		})
	}
}

func TestUnsupportedProtectionIsAGap(t *testing.T) {
	id := 123
	for _, entry := range []gitlab.AccessLevel{{AccessLevel: 40, UserID: &id}, {AccessLevel: 40, GroupID: &id}, {AccessLevel: 40, DeployKeyID: &id}} {
		m := migration{opts: migrateOptions{dryRun: true}}
		b := gitlab.ProtectedBranch{Name: "main", PushAccessLevels: []gitlab.AccessLevel{entry}}
		if err := m.protectBranch(t.Context(), b, gitlab.ProtectedBranch{}, false); err != nil {
			t.Fatal(err)
		}
		if len(m.gaps) != 1 {
			t.Fatalf("unsupported protection silently accepted: %+v", entry)
		}
		if sameProtection(b, gitlab.ProtectedBranch{Name: "main"}) {
			t.Fatal("verification ignored protection identity")
		}
	}
}

func TestVerifyDetectsProtectionDrift(t *testing.T) {
	old := gitlab.ProtectedBranch{Name: "main", PushAccessLevels: []gitlab.AccessLevel{{AccessLevel: 40}}}
	for _, field := range []string{"push", "merge", "unprotect", "code owners", "force"} {
		t.Run(field, func(t *testing.T) {
			want := old
			switch field {
			case "push":
				want.PushAccessLevels = []gitlab.AccessLevel{{AccessLevel: 30}}
			case "merge":
				want.MergeAccessLevels = []gitlab.AccessLevel{{AccessLevel: 30}}
			case "unprotect":
				want.UnprotectAccessLevels = []gitlab.AccessLevel{{AccessLevel: 40}}
			case "code owners":
				want.CodeOwnerApprovalRequired = true
			case "force":
				want.AllowForcePush = true
			}
			m := migration{opts: migrateOptions{dryRun: true, verify: true}}
			if err := m.protectBranch(t.Context(), want, old, true); err != nil {
				t.Fatal(err)
			}
			if len(m.gaps) != 1 {
				t.Fatalf("verification missed %s drift: %v", field, m.rows)
			}
		})
	}
}
