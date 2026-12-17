package gitlabcli

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab"
	outcome "github.com/ftarasenko/koc/internal/migration"
)

func TestMigrationRejectsBroaderDestinationBeforeWrites(t *testing.T) {
	src, _ := seedSource(t)
	dst := seedDestination(t)
	dst.AddProject("project_k/deployments", "region-a", map[string]any{"visibility": "public"})
	_, err := migrate(t, src, dst, migrateOptions{})
	if err == nil || !strings.Contains(err.Error(), "visibility") {
		t.Fatalf("public destination accepted: %v", err)
	}
	if writes(dst) != 0 {
		t.Fatalf("visibility refusal wrote: %v", dst.Requests)
	}
}

func TestEmptyDestinationKeepsAdministratorProtection(t *testing.T) {
	for _, sourceProtects := range []bool{false, true} {
		t.Run(map[bool]string{false: "no source rule", true: "different source rule"}[sourceProtects], func(t *testing.T) {
			src, sp := seedSource(t)
			if !sourceProtects {
				sp.Protected = slices.DeleteFunc(sp.Protected, func(b gitlab.ProtectedBranch) bool { return b.Name == "master" })
			}
			dst := seedDestination(t)
			dp := dst.AddProject("project_k/deployments", "region-a", nil)
			dp.Protected = []gitlab.ProtectedBranch{{Name: "master", PushAccessLevels: []gitlab.AccessLevel{{AccessLevel: 30}}, MergeAccessLevels: []gitlab.AccessLevel{{AccessLevel: 30}}}}
			if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
				t.Fatal(err)
			}
			for _, rule := range dp.Protected {
				if rule.Name == "master" {
					if len(rule.MergeAccessLevels) != 1 || rule.MergeAccessLevels[0].AccessLevel != 30 {
						t.Fatalf("administrator rule replaced: %+v", rule)
					}
					return
				}
			}
			t.Fatal("administrator protection removed")
		})
	}
}

func TestVerifyRefConflictContinuesMetadata(t *testing.T) {
	src, _ := seedSource(t)
	dst := seedDestination(t)
	dp := dst.AddProject("project_k/deployments", "region-a", nil)
	dst.Commit(dp, "master", map[string]string{"other": "destination"}, "unrelated")
	dst.Settle(dp)
	rows, err := migrate(t, src, dst, migrateOptions{verify: true})
	if !errors.Is(err, outcome.ErrPartial) {
		t.Fatalf("verify conflict error=%v; want ErrPartial", err)
	}
	if find(rows, "variable", "PLAIN") == nil {
		t.Fatal("verify stopped before checking metadata")
	}
	if writes(dst) != 0 {
		t.Fatal("verify wrote changes")
	}
}

func TestOpenMergeRequestBlocksUpdatesBeforeWrites(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	dp := dst.Project("project_k/deployments/region-a")
	dp.OpenMRs = 1
	dp.OpenMRBranches = []string{"master"}
	src.Commit(sp, "master", map[string]string{"change": "new"}, "new change")
	before := writes(dst)
	_, err := migrate(t, src, dst, migrateOptions{})
	if err == nil || !strings.Contains(err.Error(), "merge request") {
		t.Fatalf("MR branch update accepted: %v", err)
	}
	if writes(dst) != before {
		t.Fatalf("MR refusal wrote changes: %v", dst.Requests)
	}
	dp.OpenMRBranches = []string{"unrelated"}
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatalf("unrelated MR blocked migration: %v", err)
	}
}

func TestDestinationVisibilityOrdering(t *testing.T) {
	for _, src := range []string{"private", "internal", "public"} {
		for _, dst := range []string{"private", "internal", "public"} {
			t.Run(src+" to "+dst, func(t *testing.T) {
				m := migration{srcProj: &gitlab.Project{Attrs: map[string]any{"visibility": src, "repository_access_level": "enabled"}}, dstProj: &gitlab.Project{Attrs: map[string]any{"visibility": dst, "repository_access_level": "enabled"}}}
				wantRefusal := (src == "private" && dst != "private") || (src == "internal" && dst == "public")
				if err := m.checkVisibility(); (err != nil) != wantRefusal {
					t.Fatalf("visibility error=%v, refusal expected=%t", err, wantRefusal)
				}
			})
		}
	}
}

func TestIncludesResolveDefaultAndCommitSHA(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)
	ci := dst.Project("project_k/ci")
	dst.Settle(ci)
	sha := dst.Ref(ci, "refs/heads/ks2026.2")
	doc := "include:\n  - project: missing/project\n    file: ci.yml\n  - project: project_k/ci\n    file: ci.yml\n  - project: project_k/ci\n    ref: " + sha + "\n    file: ci.yml\n"
	src.Commit(sp, "master", map[string]string{".gitlab-ci.yml": doc}, "includes")
	rows, err := migrate(t, src, dst, migrateOptions{dryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	wantAction(t, rows, "check", "missing/project@", "warning")
	for _, name := range []string{"project_k/ci@", "project_k/ci@" + sha} {
		if row := find(rows, "check", name); row != nil {
			t.Fatalf("valid include warned: %+v", row)
		}
	}
}

func TestRepositoryAccessBeforePush(t *testing.T) {
	src, sp := seedSource(t)
	sp.Attrs["visibility"] = "public"
	sp.Attrs["repository_access_level"] = "private"
	dst := seedDestination(t)
	dst.AddProject("project_k/deployments", "region-a", map[string]any{"visibility": "public"})
	_, err := migrate(t, src, dst, migrateOptions{})
	if err == nil || !strings.Contains(err.Error(), "repository access") || writes(dst) != 0 {
		t.Fatalf("err=%v writes=%d", err, writes(dst))
	}
}

func TestRestoreAfterLostProtectionResponse(t *testing.T) {
	var enabled, attempted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode([]gitlab.ProtectedBranch{{Name: "main", AllowForcePush: enabled.Load()}})
			return
		}
		var body struct {
			Allow bool `json:"allow_force_push"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		enabled.Store(body.Allow)
		if body.Allow {
			attempted.Store(true)
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	dst, err := gitlab.New(gitlab.Config{URL: srv.URL, Token: "test"})
	if err != nil {
		t.Fatal(err)
	}
	m := migration{env: migrateEnv{dst: dst}, dstProj: &gitlab.Project{ID: 1}}
	err = m.push(t.Context(), []gitlab.RefUpdate{{Ref: "refs/heads/main", Force: true}})
	if err == nil || !attempted.Load() || enabled.Load() {
		t.Fatalf("err=%v enabled=%v", err, enabled.Load())
	}
}

func TestSchedulesConsumeMatchesOnce(t *testing.T) {
	a := gitlab.Schedule{Description: "nightly", Variables: []gitlab.ScheduleVariable{{Key: "mode", Value: "one"}}}
	b := a
	b.Variables = []gitlab.ScheduleVariable{{Key: "mode", Value: "two"}}
	for _, tc := range []struct {
		dst  []gitlab.Schedule
		gaps int
	}{{[]gitlab.Schedule{b, a}, 0}, {[]gitlab.Schedule{{}, {}}, 2}} {
		m := migration{opts: migrateOptions{dryRun: true}}
		if err := m.matchSchedules(t.Context(), []gitlab.Schedule{a, b}, map[string][]gitlab.Schedule{scheduleKey(a): tc.dst}); err != nil {
			t.Fatal(err)
		}
		if len(m.gaps) != tc.gaps || len(m.rows) != 2 {
			t.Fatal(m.rows)
		}
		if tc.gaps == 0 && (m.rows[0][2] != "up to date" || m.rows[1][2] != "up to date") {
			t.Fatal(m.rows)
		}
	}
}

func TestMovedProjectRejectedBeforeReuse(t *testing.T) {
	m := migration{}
	if err := m.acceptDestination(&gitlab.Project{PathWithNamespace: "other/project"}, "expected/project"); err == nil || m.dstProj != nil {
		t.Fatalf("accepted moved project: %v", err)
	}
}

// A source schedule takes the destination schedule that fits it best, so a
// destination with extra variables is not used up by a plainer source.
func TestSchedulesMatchTheClosestDestination(t *testing.T) {
	plain := gitlab.Schedule{ID: 1, Description: "nightly", Variables: []gitlab.ScheduleVariable{{Key: "mode", Value: "one"}}}
	wide := gitlab.Schedule{ID: 2, Description: "nightly", Variables: []gitlab.ScheduleVariable{{Key: "mode", Value: "one"}, {Key: "extra", Value: "x"}}}
	destPlain, destWide := plain, wide
	destPlain.ID, destWide.ID = 11, 12
	for _, src := range [][]gitlab.Schedule{{plain, wide}, {wide, plain}} {
		for _, dst := range [][]gitlab.Schedule{{destWide, destPlain}, {destPlain, destWide}} {
			m := migration{opts: migrateOptions{dryRun: true}}
			if err := m.matchSchedules(t.Context(), src, map[string][]gitlab.Schedule{scheduleKey(plain): slices.Clone(dst)}); err != nil {
				t.Fatal(err)
			}
			if len(m.gaps) != 0 || len(m.rows) != 2 || m.rows[0][2] != "up to date" || m.rows[1][2] != "up to date" {
				t.Fatalf("src %v dst %v: %v", src, dst, m.rows)
			}
		}
	}
}

// Sources {A} and {B} against destinations {A,C,D} and {A,B}: each has one
// partner, whatever the order, so nothing is rewritten.
func TestSchedulesPairWhenOneChoiceIsForced(t *testing.T) {
	v := func(keys ...string) []gitlab.ScheduleVariable {
		var out []gitlab.ScheduleVariable
		for _, k := range keys {
			out = append(out, gitlab.ScheduleVariable{Key: k, Value: "1"})
		}
		return out
	}
	sa := gitlab.Schedule{ID: 1, Description: "nightly", Variables: v("A")}
	sb := gitlab.Schedule{ID: 2, Description: "nightly", Variables: v("B")}
	d1 := gitlab.Schedule{ID: 11, Description: "nightly", Variables: v("A", "C", "D")}
	d2 := gitlab.Schedule{ID: 12, Description: "nightly", Variables: v("A", "B")}
	for _, src := range [][]gitlab.Schedule{{sa, sb}, {sb, sa}} {
		for _, dst := range [][]gitlab.Schedule{{d1, d2}, {d2, d1}} {
			m := migration{opts: migrateOptions{dryRun: true}}
			if err := m.matchSchedules(t.Context(), src, map[string][]gitlab.Schedule{scheduleKey(sa): slices.Clone(dst)}); err != nil {
				t.Fatal(err)
			}
			if len(m.gaps) != 0 || len(m.rows) != 2 || m.rows[0][2] != "up to date" || m.rows[1][2] != "up to date" {
				t.Fatalf("src %v dst %v: %v", src, dst, m.rows)
			}
		}
	}
}

// Sources {A,B} and {A} against {A,B}, {A,C,D} and {A,B,E,F}: the exact pair
// stays, the plain source takes the free destination with fewer extras, and
// the remaining pool is the widest one.
func TestSchedulesPairWithTheFewestExtras(t *testing.T) {
	v := func(keys ...string) []gitlab.ScheduleVariable {
		var out []gitlab.ScheduleVariable
		for _, k := range keys {
			out = append(out, gitlab.ScheduleVariable{Key: k, Value: "1"})
		}
		return out
	}
	ab := gitlab.Schedule{ID: 1, Description: "nightly", Variables: v("A", "B")}
	a := gitlab.Schedule{ID: 2, Description: "nightly", Variables: v("A")}
	dAB := gitlab.Schedule{ID: 11, Description: "nightly", Variables: v("A", "B")}
	dACD := gitlab.Schedule{ID: 12, Description: "nightly", Variables: v("A", "C", "D")}
	dABEF := gitlab.Schedule{ID: 13, Description: "nightly", Variables: v("A", "B", "E", "F")}
	for _, src := range [][]gitlab.Schedule{{ab, a}, {a, ab}} {
		for _, dst := range [][]gitlab.Schedule{{dAB, dACD, dABEF}, {dABEF, dACD, dAB}, {dACD, dABEF, dAB}} {
			have := map[string][]gitlab.Schedule{scheduleKey(ab): slices.Clone(dst)}
			m := migration{opts: migrateOptions{dryRun: true}}
			got := m.closestSchedules(src, have)
			for i, s := range src {
				want := map[int]int{1: 11, 2: 12}[s.ID]
				if got[i].ID != want {
					t.Fatalf("src %v dst %v: source %d got %d, want %d", src, dst, s.ID, got[i].ID, want)
				}
			}
			if left := have[scheduleKey(ab)]; len(left) != 1 || left[0].ID != 13 {
				t.Fatalf("src %v dst %v: left %v", src, dst, left)
			}
		}
	}
}
