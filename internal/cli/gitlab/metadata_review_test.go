package gitlabcli

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab"
	outcome "github.com/ftarasenko/koc/internal/migration"
)

func TestMetadataReviewProtectedTags(t *testing.T) {
	for _, identity := range []bool{false, true} {
		t.Run(map[bool]string{false: "different role", true: "identity"}[identity], func(t *testing.T) {
			src, sp := seedSource(t)
			dst := seedDestination(t)
			if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
				t.Fatal(err)
			}
			if identity {
				id := 42
				sp.ProtectedTags[0].CreateAccessLevels = append(sp.ProtectedTags[0].CreateAccessLevels, gitlab.AccessLevel{UserID: &id})
			} else {
				sp.ProtectedTags[0].CreateAccessLevels[0].AccessLevel = 30
			}
			if _, err := migrate(t, src, dst, migrateOptions{verify: true}); !errors.Is(err, outcome.ErrPartial) {
				t.Fatalf("verify = %v; want partial", err)
			}
		})
	}
}
func TestMetadataReviewDeployKeyPolicy(t *testing.T) {
	for _, expiry := range []bool{false, true} {
		t.Run(map[bool]string{false: "push", true: "expiry"}[expiry], func(t *testing.T) {
			src, _ := seedSource(t)
			dst := seedDestination(t)
			if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
				t.Fatal(err)
			}
			dp := dst.Project("project_k/deployments/region-a")
			k := dst.DeployKey(dp.DeployKeys[0])
			if expiry {
				k.ExpiresAt = nil
			} else {
				k.CanPush = true
			}
			if _, err := migrate(t, src, dst, migrateOptions{verify: true}); !errors.Is(err, outcome.ErrPartial) {
				t.Fatalf("verify = %v; want partial", err)
			}
		})
	}
}
func TestMetadataReviewExistingMemberGuards(t *testing.T) {
	for _, kind := range []string{"source blocked", "bot", "destination blocked"} {
		t.Run(kind, func(t *testing.T) {
			src, sp := seedSource(t)
			dst := seedDestination(t)
			if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
				t.Fatal(err)
			}
			dp := dst.Project("project_k/deployments/region-a")
			sp.Members[0].AccessLevel = 30
			switch kind {
			case "source blocked":
				sp.Members[0].State = "blocked"
			case "bot":
				sp.Members[0].Username = "project_7_bot_abc"
				dp.Members[0].Username = sp.Members[0].Username
			case "destination blocked":
				dp.Members[0].State = "blocked"
			}
			_, err := migrate(t, src, dst, migrateOptions{})
			if kind == "destination blocked" && !errors.Is(err, outcome.ErrPartial) {
				t.Fatalf("error=%v", err)
			}
			if dp.Members[0].AccessLevel == 30 {
				t.Fatal("guarded membership changed")
			}
		})
	}
}

func TestMetadataReviewScheduleInputs(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)
	sp.Schedules[0].Inputs = []gitlab.ScheduleInput{{Name: "mode", Value: []byte(`"safe"`)}, {Name: "enabled", Value: []byte(`true`)}}
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	dp := dst.Project("project_k/deployments/region-a")
	if len(dp.Schedules[0].Inputs) != 2 {
		t.Fatalf("inputs=%+v", dp.Schedules[0].Inputs)
	}
	sp.Schedules[0].Inputs[0].Value = []byte(`"changed"`)
	if _, err := migrate(t, src, dst, migrateOptions{verify: true}); !errors.Is(err, outcome.ErrPartial) {
		t.Fatalf("verify=%v", err)
	}
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if string(dp.Schedules[0].Inputs[0].Value) != `"changed"` {
		t.Fatalf("input=%s", dp.Schedules[0].Inputs[0].Value)
	}
	before := writes(dst)
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if writes(dst) != before {
		t.Fatal("converged inputs written")
	}
}

func TestMetadataReviewMemberWriteFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`[{"id":9,"username":"alice","state":"active"}]`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"write rejected"}`))
	}))
	defer srv.Close()
	c, err := gitlab.New(gitlab.Config{URL: srv.URL, Token: "synthetic"})
	if err != nil {
		t.Fatal(err)
	}
	m := migration{env: migrateEnv{dst: c}, dstProj: &gitlab.Project{ID: 1}}
	err = m.addMember(context.Background(), gitlab.Member{Username: "alice", State: "active", AccessLevel: 30})
	if err == nil || errors.Is(err, outcome.ErrPartial) {
		t.Fatalf("write failure=%v", err)
	}
}
