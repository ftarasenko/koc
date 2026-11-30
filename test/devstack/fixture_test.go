package devstack_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The launcher is bash 4+ (associative arrays); macOS ships 3.2.
func bash4(t *testing.T) string {
	t.Helper()
	for _, c := range []string{"bash", "/opt/homebrew/bin/bash", "/usr/local/bin/bash"} {
		p, err := exec.LookPath(c)
		if err != nil {
			continue
		}
		out, err := exec.CommandContext(t.Context(), p, "-c", "echo ${BASH_VERSINFO[0]}").Output()
		if err == nil && strings.TrimSpace(string(out)) >= "4" {
			return p
		}
	}
	t.Skip("needs bash 4 or newer")
	return ""
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

const stackrc = `CIRROS_VERSION=${CIRROS_VERSION:-"0.6.3"}
declare -A GITREPO
GITREPO["oslo.config"]=${OSLOCFG_REPO:-${GIT_BASE}/openstack/oslo.config.git}
GITREPO["python-novaclient"]=${NOVACLIENT_REPO:-${GIT_BASE}/openstack/python-novaclient.git}
`

var devstackFiles = map[string]string{
	"stack.sh": "#!/bin/sh\nexit 0\n",
	"openrc":   "export OS_AUTH_URL=http://127.0.0.1/identity\nexport OS_USERNAME=admin\n",
	"stackrc":  stackrc,
}

// repo describes one synthetic upstream project.
type repo struct {
	branches []string
	tags     []string // annotated
	files    map[string]string
}

// fixture is a directory of bare repositories laid out like GitHub's
// openstack/<project>, plus a "forks" tree for refs-file overrides.
type fixture struct {
	t    *testing.T
	root string
	base string // GIT_BASE
	sha  map[string]string
}

var projects = []string{
	"devstack", "requirements", "keystone", "glance", "neutron", "nova", "placement", "cinder", "swift",
	"neutron-dynamic-routing", "neutron-vpnaas", "neutron-fwaas", "networking-bgpvpn", "tap-as-a-service",
	"designate", "ironic", "barbican", "octavia", "ovn-octavia-provider",
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, root: t.TempDir(), sha: map[string]string{}}
	f.base = "file://" + f.root
	for _, p := range projects {
		r := repo{branches: []string{"stable/2025.1", "stable/2024.1"}}
		switch p {
		case "nova":
			// Moved on from stable/ for the older series.
			r.branches = []string{"stable/2025.1", "unmaintained/2024.1"}
		case "neutron-fwaas":
			r.branches = []string{"stable/2025.1"}
			r.tags = []string{"2024.1-eol"}
		case "devstack":
			r.files = devstackFiles
		}
		f.mk("openstack/"+p, r)
	}
	f.mk("forks/nova", repo{branches: []string{"my-branch"}, tags: []string{"v1.0"}})
	f.mk("forks/requirements", repo{branches: []string{"stable/2025.1"}})
	f.mk("forks/designate", repo{branches: []string{"dev"}})
	f.mk("forks/oslo.config", repo{branches: []string{"feat"}})
	f.mk("forks/python-novaclient", repo{branches: []string{"feat"}})
	f.mk("forks/devstack", repo{branches: []string{"my-ds"}, files: devstackFiles})
	return f
}

// mk makes a bare repository root/<path> and records the SHA of each branch
// (sha["<path>@<branch>"]) and each tag's commit (sha["<path>@<tag>"]).
func (f *fixture) mk(path string, r repo) {
	f.t.Helper()
	work := filepath.Join(f.t.TempDir(), "w")
	if err := os.MkdirAll(work, 0o750); err != nil {
		f.t.Fatal(err)
	}
	git(f.t, work, "init", "-q", "-b", "main")
	for name, body := range r.files {
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o700); err != nil { //nolint:gosec // fixture
			f.t.Fatal(err)
		}
		git(f.t, work, "add", name)
	}
	git(f.t, work, "commit", "-q", "--allow-empty", "-m", path)
	head := git(f.t, work, "rev-parse", "HEAD")
	f.sha[path+"@main"] = head
	for _, b := range r.branches {
		git(f.t, work, "branch", b)
		f.sha[path+"@"+b] = head
	}
	for _, tg := range r.tags {
		git(f.t, work, "tag", "-a", "-m", tg, tg)
		f.sha[path+"@"+tg] = head
	}
	dst := filepath.Join(f.root, path)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		f.t.Fatal(err)
	}
	git(f.t, work, "clone", "-q", "--bare", ".", dst)
	git(f.t, dst, "config", "uploadpack.allowAnySHA1InWant", "true")
}

func (f *fixture) url(path string) string { return f.base + "/" + path }

type result struct {
	stdout, stderr string
	rc             int
	logDir, dsDir  string
	conf           string // the logged local.conf
	refs           string
}

type opts struct {
	args  []string
	env   []string // KEY=VALUE, last wins
	files map[string]string
}

// run executes the launcher with a clean environment.
func (f *fixture) run(t *testing.T, script string, o opts) result {
	t.Helper()
	dir := t.TempDir()
	r := result{logDir: filepath.Join(dir, "logs"), dsDir: filepath.Join(dir, "devstack")}
	osrel := filepath.Join(dir, "os-release")
	kvm := filepath.Join(dir, "kvm")
	for p, body := range map[string]string{
		osrel: "ID=ubuntu\nVERSION_ID=\"24.04\"\nPRETTY_NAME=\"Ubuntu 24.04\"\n",
		kvm:   "",
	} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{script, "--log-dir", r.logDir, "--devstack-dir", r.dsDir}
	args = append(args, o.args...)
	cmd := exec.CommandContext(t.Context(), bash4(t), args...)
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_BASE=" + f.base, "OS_RELEASE_FILE=" + osrel, "KVM_DEVICE=" + kvm, "DEST=/opt/stack",
	}, o.env...)
	for name, body := range o.files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		r.rc = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	r.stdout, r.stderr = so.String(), se.String()
	if b, err := os.ReadFile(filepath.Join(r.logDir, "local.conf")); err == nil {
		r.conf = string(b)
	}
	if b, err := os.ReadFile(filepath.Join(r.logDir, "refs.txt")); err == nil {
		r.refs = string(b)
	}
	return r
}

// dryRun is run with --dry-run.
func (f *fixture) dryRun(t *testing.T, script string, o opts) result {
	o.args = append([]string{"--dry-run"}, o.args...)
	return f.run(t, script, o)
}

var shaRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// refsMap parses refs.txt into project -> [ref, sha].
func refsMap(t *testing.T, refs string) map[string][2]string {
	t.Helper()
	m := map[string][2]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(refs), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || !shaRE.MatchString(fields[2]) {
			t.Fatalf("refs.txt line is not \"<project> <ref> <sha>\": %q", line)
		}
		m[fields[0]] = [2]string{fields[1], fields[2]}
	}
	return m
}
