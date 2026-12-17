package gitlabcli

import (
	"errors"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab"
	outcome "github.com/ftarasenko/koc/internal/migration"
)

func TestMetadataPreservesExistingVariableWithoutConsent(t *testing.T) {
	for _, verify := range []bool{false, true} {
		t.Run(map[bool]string{false: "migration", true: "verify"}[verify], func(t *testing.T) {
			m := migration{opts: migrateOptions{dryRun: true, verify: verify}}
			src := gitlab.Variable{Key: "X", Value: strp("source")}
			dst := src
			dst.Value = strp("destination")
			if err := m.syncVariable(t.Context(), src, dst, true); err != nil {
				t.Fatal(err)
			}
			if len(m.gaps) != 1 {
				t.Fatalf("variable drift not reported: %v", m.rows)
			}
		})
	}
}
func TestMetadataHiddenVariableIsUnverified(t *testing.T) {
	for _, where := range []string{"source", "destination", "both"} {
		t.Run(where, func(t *testing.T) {
			m := migration{opts: migrateOptions{dryRun: true}}
			src := gitlab.Variable{Key: "X", Value: strp("known")}
			dst := src
			if where != "destination" {
				src.Value = nil
			}
			if where != "source" {
				dst.Value = nil
			}
			if err := m.syncVariable(t.Context(), src, dst, true); err != nil {
				t.Fatal(err)
			}
			if len(m.gaps) != 1 {
				t.Fatalf("unreadable variable accepted: %v", m.rows)
			}
		})
	}
}
func TestMetadataPreservesExistingMemberWithoutConsent(t *testing.T) {
	m := migration{opts: migrateOptions{dryRun: true}}
	src := gitlab.Member{Username: "alice", State: "active", AccessLevel: 30}
	dst := src
	dst.AccessLevel = 40
	if err := m.syncMember(t.Context(), src, dst); err != nil {
		t.Fatal(err)
	}
	if len(m.gaps) != 1 {
		t.Fatalf("member drift not reported: %v", m.rows)
	}
}

func TestVerifyProjectSettingsReportsSupportedDrift(t *testing.T) {
	m := migration{srcProj: &gitlab.Project{Attrs: map[string]any{"visibility": "private", "lfs_enabled": true, "topics": []any{"b", "a"}, "id": 1}}, dstProj: &gitlab.Project{Attrs: map[string]any{"visibility": "public", "lfs_enabled": false, "topics": []any{"a", "b"}, "id": 2}}}
	m.verifyProjectSettings()
	if len(m.gaps) != 2 {
		t.Fatalf("settings differences=%v", m.rows)
	}
}

func TestMetadataOverwriteConsentAndVerification(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	dp := dst.Project("project_k/deployments/region-a")
	sp.Variables[0].Value = strp("changed")
	sp.Members[0].AccessLevel = 30
	before := writes(dst)
	if _, err := migrate(t, src, dst, migrateOptions{}); !errors.Is(err, outcome.ErrPartial) {
		t.Fatalf("default drift=%v", err)
	}
	if writes(dst) != before || *dp.Variables[0].Value != "plain" || dp.Members[0].AccessLevel != 40 {
		t.Fatal("default migration overwrote destination")
	}
	if _, err := migrate(t, src, dst, migrateOptions{verify: true, overwriteVariables: true, overwriteMembers: true}); !errors.Is(err, outcome.ErrPartial) {
		t.Fatalf("verify with consent=%v", err)
	}
	if writes(dst) != before {
		t.Fatal("verification wrote metadata")
	}
	if _, err := migrate(t, src, dst, migrateOptions{overwriteVariables: true, overwriteMembers: true}); err != nil {
		t.Fatal(err)
	}
	if *dp.Variables[0].Value != "changed" || dp.Members[0].AccessLevel != 30 {
		t.Fatal("explicit overwrite did not synchronize metadata")
	}
	if _, err := migrate(t, src, dst, migrateOptions{verify: true}); err != nil {
		t.Fatal(err)
	}
}
