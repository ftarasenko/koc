package gitlabcli

import (
	"errors"
	"testing"

	outcome "github.com/ftarasenko/koc/internal/migration"
)

func TestMigrateReadOnlyLFSNeverStartsUpload(t *testing.T) {
	for _, verify := range []bool{false, true} {
		name := "dry_run"
		if verify {
			name = "verify"
		}
		t.Run(name, func(t *testing.T) {
			src, p := seedSource(t)
			dst := seedDestination(t)
			pointer := src.AddLFS(p, []byte("synthetic LFS payload"))
			src.Commit(p, "master", map[string]string{"payload.bin": pointer}, "LFS fixture")
			if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
				t.Fatal(err)
			}
			dst.Project("project_k/deployments/region-a").LFS = nil
			beforeUpload := dst.Requests["LFS upload"]
			beforeDownload := dst.Requests["LFS download"]
			rows, err := migrate(t, src, dst, migrateOptions{dryRun: !verify, verify: verify})
			if verify && !errors.Is(err, outcome.ErrPartial) {
				t.Fatalf("verify err=%v", err)
			}
			if !verify && err != nil {
				t.Fatal(err)
			}
			if dst.Requests["LFS upload"] != beforeUpload {
				t.Fatal("read-only inspection initiated upload batch")
			}
			if dst.Requests["LFS download"] <= beforeDownload {
				t.Fatal("missing read-only inspection batch")
			}
			if len(rows) == 0 {
				t.Fatal("missing object was not reported")
			}
		})
	}
}
