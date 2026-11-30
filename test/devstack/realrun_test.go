package devstack_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// TestRealRunOutputs runs the launcher for real against a stand-in devstack
// (its stack.sh exits 0) and a stand-in openstack client, to pin what lands in
// the log directory: the exact local.conf, functional.env with and without
// swift, and refs.txt after the run. Linux only (free, df -B).
func TestRealRunOutputs(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("needs Linux and a non-root user")
	}
	for _, tool := range []string{"free", "nproc"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs %s", tool)
		}
	}
	// The script needs GNU df (--output); a busybox image has neither.
	if err := exec.CommandContext(t.Context(), "df", "-B1M", "--output=used", "/").Run(); err != nil {
		t.Skipf("needs GNU df: %v", err)
	}
	f := newFixture(t)
	bin := t.TempDir()
	fake := `#!/bin/sh
case "$*" in
*"image list"*) echo cirros-0.6.3-x86_64-disk ;;
*"ec2 credentials create"*) printf 'AKEY\nSKEY\n' ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "openstack"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	path := bin + ":" + os.Getenv("PATH")

	for _, tc := range []struct {
		name, features, exclude string
		swift                   bool
	}{
		{"with swift", "core", "", true},
		{"without swift", "core,-swift", "swift", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dest := t.TempDir()
			// stack.sh leaves nova checked out at a commit of its own.
			git(t, dest, "init", "-q", "nova")
			git(t, filepath.Join(dest, "nova"), "commit", "-q", "--allow-empty", "-m", "local")
			local := git(t, filepath.Join(dest, "nova"), "rev-parse", "HEAD")

			r := must(t, f.run(t, scriptPath(t), opts{
				args: []string{"--series", "2025.1", "--features", tc.features, "--dest", dest},
				env:  []string{"PATH=" + path, "DEVSTACK_ADMIN_PASSWORD=Zq7x9vPassWord1"},
			}))
			m := refsMap(t, r.refs)
			if m["nova"][1] != local || m["devstack"][1] != f.sha["openstack/devstack@stable/2025.1"] {
				t.Errorf("refs.txt after the run: %v", m)
			}
			env, err := os.ReadFile(filepath.Join(r.logDir, "functional.env"))
			if err != nil {
				t.Fatal(err)
			}
			contains(t, "functional.env", string(env), "KOC_FT_FEATURES=core", "KOC_FT_IMAGE=cirros-0.6.3-x86_64-disk", "KOC_FT_BACKEND=ovn")
			if tc.swift {
				contains(t, "functional.env", string(env), "AWS_ACCESS_KEY_ID=AKEY", "AWS_SECRET_ACCESS_KEY=SKEY")
				lacks(t, "functional.env", string(env), "KOC_FT_EXCLUDE")
			} else {
				lacks(t, "functional.env", string(env), "AWS_")
				contains(t, "functional.env", string(env), "KOC_FT_EXCLUDE=swift")
			}
			exact, err := os.ReadFile(filepath.Join(r.dsDir, "local.conf"))
			if err != nil {
				t.Fatal(err)
			}
			contains(t, "devstack local.conf", string(exact), "ADMIN_PASSWORD=Zq7x9vPassWord1")
			lacks(t, "logged local.conf", r.conf, "Zq7x9vPassWord1")
			if st, err := os.Stat(filepath.Join(r.dsDir, "local.conf")); err != nil || st.Mode().Perm() != 0o600 {
				t.Errorf("devstack local.conf mode: %v %v", st, err)
			}
			bj, err := os.ReadFile(filepath.Join(r.logDir, "bringup.json"))
			if err != nil {
				t.Fatal(err)
			}
			contains(t, "bringup.json", string(bj), `"stack_rc": 0`, `"exclude": "`+tc.exclude+`"`)
		})
	}
}
