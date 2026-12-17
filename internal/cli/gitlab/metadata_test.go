package gitlabcli

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab"
	"github.com/ftarasenko/koc/internal/gitlab/gitlabtest"
	outcome "github.com/ftarasenko/koc/internal/migration"
)

func TestMigrateRepairsSchedule(t *testing.T) {
	src, _ := seedSource(t)
	dst := seedDestination(t)
	dst.FailScheduleVariables = 1
	if _, err := migrate(t, src, dst, migrateOptions{activateSchedules: true}); err == nil {
		t.Fatal("schedule variable failure was ignored")
	}
	dp := dst.Project("project_k/deployments/region-a")
	if len(dp.Schedules) != 1 || dp.Schedules[0].Active || len(dp.Schedules[0].Variables) != 0 {
		t.Fatalf("partially created schedules = %+v", dp.Schedules)
	}
	dp.Schedules[0].CronTimezone = "Asia/Tokyo"
	before := writes(dst)
	if _, err := migrate(t, src, dst, migrateOptions{verify: true}); err == nil {
		t.Fatal("verify accepted incomplete schedule")
	}
	if writes(dst) != before {
		t.Fatal("verify wrote schedule changes")
	}
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(dp.Schedules) != 1 || len(dp.Schedules[0].Variables) != 1 || dp.Schedules[0].Variables[0].Value != "dry" {
		t.Fatalf("schedules = %+v", dp.Schedules)
	}
	if dp.Schedules[0].CronTimezone != "UTC" {
		t.Fatalf("timezone = %q", dp.Schedules[0].CronTimezone)
	}
	dp.Schedules[0].Variables[0].Value = "wrong"
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if dp.Schedules[0].Variables[0].Value != "dry" {
		t.Fatal("schedule variable was not updated")
	}
	before = writes(dst)
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if writes(dst) != before {
		t.Fatal("converged schedule was written again")
	}
}

func TestMigrateScheduleActivation(t *testing.T) {
	src, _ := seedSource(t)
	dst := seedDestination(t)
	if _, err := migrate(t, src, dst, migrateOptions{activateSchedules: true}); err != nil {
		t.Fatal(err)
	}
	dp := dst.Project("project_k/deployments/region-a")
	if !dp.Schedules[0].Active || len(dp.Schedules[0].Variables) != 1 {
		t.Fatalf("schedule = %+v", dp.Schedules[0])
	}
	before := writes(dst)
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if !dp.Schedules[0].Active || writes(dst) != before {
		t.Fatal("rerun changed existing activation")
	}
}

func TestMigrateUpdatesMember(t *testing.T) {
	for _, tc := range []struct {
		name   string
		level  int
		expiry *string
	}{
		{"role", 30, strp("2030-01-01")},
		{"expiration", 40, strp("2031-02-01")},
		{"clear expiration", 40, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, sp := seedSource(t)
			dst := seedDestination(t)
			if _, err := migrate(t, src, dst, migrateOptions{overwriteMembers: true}); err != nil {
				t.Fatal(err)
			}
			dp := dst.Project("project_k/deployments/region-a")
			sp.Members[0].AccessLevel = tc.level
			sp.Members[0].ExpiresAt = tc.expiry
			if _, err := migrate(t, src, dst, migrateOptions{verify: true}); err == nil {
				t.Fatal("verify accepted different membership")
			}
			if _, err := migrate(t, src, dst, migrateOptions{overwriteMembers: true}); err != nil {
				t.Fatal(err)
			}
			if dp.Members[0].AccessLevel != tc.level || deref(dp.Members[0].ExpiresAt) != deref(tc.expiry) {
				t.Fatalf("member = %+v", dp.Members[0])
			}
			before := writes(dst)
			if _, err := migrate(t, src, dst, migrateOptions{overwriteMembers: true}); err != nil {
				t.Fatal(err)
			}
			if writes(dst) != before {
				t.Fatal("converged member was written again")
			}
		})
	}
}

// A member the destination lacks is required work; access-token bots and users
// blocked on the source are not.
func TestMigrateMissingMemberIsPartial(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)
	sp.Members = append(sp.Members,
		gitlab.Member{Username: "project_7_bot_0a1b2c", State: "active", AccessLevel: 40},
		gitlab.Member{Username: "former", State: "blocked", AccessLevel: 30})
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatalf("bot and blocked members: %v", err)
	}
	if rows, err := migrate(t, src, dst, migrateOptions{verify: true}); err != nil || len(rows) != 0 {
		t.Fatalf("verify: rows %v, err %v", rows, err)
	}
	sp.Members = append(sp.Members, gitlab.Member{Username: "missing", State: "active", AccessLevel: 30})
	if rows, err := migrate(t, src, dst, migrateOptions{dryRun: true}); err != nil {
		t.Fatalf("dry run: rows %v, err %v", rows, err)
	}
	if _, err := migrate(t, src, dst, migrateOptions{}); !errors.Is(err, outcome.ErrPartial) {
		t.Fatalf("migrate: %v", err)
	}
	rows, err := migrate(t, src, dst, migrateOptions{verify: true})
	if !errors.Is(err, outcome.ErrPartial) || len(rows) != 1 || rows[0].Name != "missing" {
		t.Fatalf("verify: rows %v, err %v", rows, err)
	}
}

// Ctrl-C during a member lookup or add stops the run instead of being reported as a member left behind.
func TestMembersStopOnCancel(t *testing.T) {
	for _, stage := range []string{"lookup", "add"} {
		t.Run(stage, func(t *testing.T) {
			src := gitlabtest.New(t, "18.2.8")
			src.AddNamespace("group")
			p := src.AddProject("group", "project", nil)
			p.Members = []gitlab.Member{{Username: "alice", State: "active", AccessLevel: 30}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasPrefix(r.URL.Path, "/api/v4/users"):
					if stage == "lookup" {
						cancel()
						return
					}
					_, _ = w.Write([]byte(`[{"id":9,"username":"alice","state":"active"}]`))
				case r.Method == http.MethodPost:
					cancel()
				default:
					_, _ = w.Write([]byte(`[]`))
				}
			}))
			defer server.Close()
			sc, err := gitlab.New(src.Config())
			if err != nil {
				t.Fatal(err)
			}
			dc, err := gitlab.New(gitlab.Config{URL: server.URL, Token: "synthetic"})
			if err != nil {
				t.Fatal(err)
			}
			m := migration{env: migrateEnv{src: sc, dst: dc}, srcProj: &gitlab.Project{ID: p.ID}, dstProj: &gitlab.Project{ID: 1}}
			if err := m.members(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation = %v", err)
			}
		})
	}
}

func TestMigrateUnsupportedProtectionReturnsPartial(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)
	id := 123
	sp.Protected[0].PushAccessLevels = append(sp.Protected[0].PushAccessLevels, gitlab.AccessLevel{UserID: &id, AccessLevel: 40})
	rows, err := migrate(t, src, dst, migrateOptions{})
	if !errors.Is(err, outcome.ErrPartial) {
		t.Fatalf("migration error=%v; want partial", err)
	}
	wantAction(t, rows, "protected branch", "master", "not copied")
	before := writes(dst)
	rows, err = migrate(t, src, dst, migrateOptions{verify: true})
	if !errors.Is(err, outcome.ErrPartial) {
		t.Fatalf("verify error=%v; want partial", err)
	}
	wantAction(t, rows, "protected branch", "master", "not copied")
	if writes(dst) != before {
		t.Fatal("verify wrote protection changes")
	}
}
