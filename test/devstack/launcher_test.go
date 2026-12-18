// Package devstack_test dry-runs scripts/devstack/up.sh against synthetic git
// repositories: no network, no devstack, no root. It pins the launcher's
// contract (flags, environment, refs.txt) and that its defaults did not move.
//
// The golden files in testdata/ are the old launcher's output for the same
// fixtures. To regenerate them from a script, run with
// UP_GOLDEN_SCRIPT=<path> (the script must read OS_RELEASE_FILE like up.sh).
package devstack_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const script = "../../scripts/devstack/up.sh"

func scriptPath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(script)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func must(t *testing.T, r result) result {
	t.Helper()
	if r.rc != 0 {
		t.Fatalf("rc=%d\nstderr: %s", r.rc, r.stderr)
	}
	return r
}

func contains(t *testing.T, what, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, text)
		}
	}
}

func lacks(t *testing.T, what, text string, unwanted ...string) {
	t.Helper()
	for _, w := range unwanted {
		if strings.Contains(text, w) {
			t.Errorf("%s has %q:\n%s", what, w, text)
		}
	}
}

func TestDefaultsUnchanged(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, tc := range []struct{ series, golden string }{
		{"2025.1", "defaults-2025.1.local.conf"}, // OVN
		{"2024.1", "defaults-2024.1.local.conf"}, // OVS; nova unmaintained, fwaas -eol
	} {
		t.Run(tc.series, func(t *testing.T) {
			t.Parallel()
			gen := os.Getenv("UP_GOLDEN_SCRIPT")
			sc := scriptPath(t)
			if gen != "" {
				sc = gen
			}
			r := must(t, f.dryRun(t, sc, opts{args: []string{"--series", tc.series, "--features", "core,net,dns,ironic,keymanager", "--dest", "/opt/stack"}}))
			got := strings.NewReplacer(r.logDir, "@LOG@", f.base, "@GIT@").Replace(r.conf)
			path := filepath.Join("testdata", tc.golden)
			if gen != "" {
				if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Errorf("local.conf differs from %s:\n%s", path, got)
			}
			m := refsMap(t, r.refs)
			if tc.series == "2024.1" {
				if m["nova"][0] != "unmaintained/2024.1" || m["neutron-fwaas"][0] != "2024.1-eol" {
					t.Errorf("resolver fallbacks: %v", m)
				}
				// An annotated -eol tag resolves to its commit, not the tag object.
				if m["neutron-fwaas"][1] != f.sha["openstack/neutron-fwaas@2024.1-eol"] {
					t.Errorf("tag not peeled: %v", m["neutron-fwaas"])
				}
			}
			if _, err := os.Stat(r.dsDir); err == nil {
				t.Error("a dry run left a devstack checkout")
			}
			if ents, _ := filepath.Glob(filepath.Join(r.logDir, ".up.*")); len(ents) > 0 {
				t.Errorf("scratch left behind: %v", ents)
			}
		})
	}
}

func TestOverridesAndLibraries(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	novaSHA := f.sha["forks/nova@my-branch"]
	refsFile := "# the sandbox's refs\r\n" +
		"devstack=" + f.url("forks/devstack") + "@my-ds\r\n" +
		"requirements: \"" + f.url("forks/requirements") + "@stable/2025.1\"  # quoted, with a comment\n" +
		"\n" +
		"nova=" + f.url("forks/nova") + "@my-branch\n" +
		"designate: " + f.url("forks/designate") + "@" + f.sha["forks/designate@dev"] + "\n" +
		"oslo.config=" + f.url("forks/oslo.config") + "@feat\n" +
		"python-novaclient=" + f.url("forks/python-novaclient") + "@feat\n" +
		"watcher=" + f.url("forks/nova") + "@v1.0\n"
	r := must(t, f.dryRun(t, scriptPath(t), opts{
		args:  []string{"--series", "2025.1", "--refs-file", "refs.yaml"},
		env:   []string{"LIBS_FROM_GIT=oslo.config,python-novaclient,oslo.db"},
		files: map[string]string{"refs.yaml": refsFile},
	}))
	contains(t, "local.conf", r.conf,
		"NOVA_REPO="+f.url("forks/nova"), "NOVA_BRANCH=my-branch",
		"REQUIREMENTS_REPO="+f.url("forks/requirements"), "REQUIREMENTS_BRANCH=stable/2025.1",
		"enable_plugin designate "+f.url("forks/designate")+" "+f.sha["forks/designate@dev"],
		"LIBS_FROM_GIT=oslo.config,python-novaclient,oslo.db",
		"OSLOCFG_REPO="+f.url("forks/oslo.config"), "OSLOCFG_BRANCH=feat",
		"NOVACLIENT_REPO="+f.url("forks/python-novaclient"), "NOVACLIENT_BRANCH=feat",
	)
	// Everything without an entry keeps the old behavior.
	contains(t, "local.conf", r.conf, "KEYSTONE_BRANCH=stable/2025.1", "enable_plugin neutron "+f.url("openstack/neutron")+" stable/2025.1")
	lacks(t, "local.conf", r.conf, "KEYSTONE_REPO", "OSLODB_", "WATCHER")
	contains(t, "stdout", r.stdout, "devstack my-ds")
	contains(t, "stderr", r.stderr, "watcher is not used")

	m := refsMap(t, r.refs)
	for p, want := range map[string][2]string{
		"nova":         {"my-branch", novaSHA},
		"designate":    {f.sha["forks/designate@dev"], f.sha["forks/designate@dev"]},
		"devstack":     {"my-ds", f.sha["forks/devstack@my-ds"]},
		"oslo.config":  {"feat", f.sha["forks/oslo.config@feat"]},
		"keystone":     {"stable/2025.1", f.sha["openstack/keystone@stable/2025.1"]},
		"requirements": {"stable/2025.1", f.sha["forks/requirements@stable/2025.1"]},
	} {
		if m[p] != want {
			t.Errorf("refs.txt %s = %v, want %v", p, m[p], want)
		}
	}
	lacks(t, "refs.txt", r.refs, "://", "watcher")
	if strings.Count(r.refs, "\n") != len(m) || !sortedLines(r.refs) {
		t.Errorf("refs.txt is not one sorted line per project:\n%s", r.refs)
	}
}

func sortedLines(s string) bool {
	prev := ""
	for l := range strings.SplitSeq(strings.TrimSpace(s), "\n") {
		if l < prev {
			return false
		}
		prev = l
	}
	return true
}

func TestGitBaseFlagBeatsEnv(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := must(t, f.dryRun(t, scriptPath(t), opts{
		args: []string{"--series", "2025.1", "--git-base", f.base},
		env:  []string{"GIT_BASE=file:///nonexistent"},
	}))
	contains(t, "local.conf", r.conf, "GIT_BASE="+f.base)
}

func TestExclusions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := must(t, f.dryRun(t, scriptPath(t), opts{args: []string{"--series", "2025.1", "--features", "core,net,-swift,-bgpvpn,-taas"}}))
	lacks(t, "local.conf", r.conf, "s-proxy", "s3api", "SWIFT_BRANCH", "etc/swift", "enable_service s-", "enable_plugin networking-bgpvpn", "enable_plugin tap-as-a-service", "enable_service taas")
	contains(t, "local.conf", r.conf, "disable_service c-bak", "enable_plugin neutron-vpnaas", "enable_plugin neutron-fwaas", "enable_plugin neutron-dynamic-routing", "VOLUME_BACKING_FILE_SIZE=10G")
	lacks(t, "refs.txt", r.refs, "swift", "bgpvpn", "tap-as-a-service")
	contains(t, "stdout", r.stdout, "features core,net, exclude swift,bgpvpn,taas")

	// One exclusion at a time leaves the rest.
	r = must(t, f.dryRun(t, scriptPath(t), opts{args: []string{"--series", "2024.1", "--features", "core,net,-taas"}}))
	contains(t, "local.conf", r.conf, "enable_plugin networking-bgpvpn", "s-proxy s3api c-bak", "SWIFT_BRANCH=stable/2024.1")
	lacks(t, "local.conf", r.conf, "enable_plugin tap-as-a-service", "enable_service taas", "disable_service c-bak")

	// -vpnaas drops the plugin and, under OVN, its agent; the other plugins stay.
	r = must(t, f.dryRun(t, scriptPath(t), opts{args: []string{"--series", "2025.1", "--features", "core,net,-vpnaas"}}))
	lacks(t, "local.conf", r.conf, "enable_plugin neutron-vpnaas", "q-ovn-vpn-agent")
	lacks(t, "refs.txt", r.refs, "neutron-vpnaas")
	contains(t, "local.conf", r.conf, "enable_plugin neutron-fwaas", "enable_plugin networking-bgpvpn", "enable_plugin tap-as-a-service")
	contains(t, "stdout", r.stdout, "exclude vpnaas")
	r = must(t, f.dryRun(t, scriptPath(t), opts{args: []string{"--series", "2025.1", "--features", "core,net"}}))
	contains(t, "local.conf", r.conf, "enable_plugin neutron-vpnaas", "enable_service q-ovn-vpn-agent")

	// An exclusion for a feature that is off only warns.
	r = must(t, f.dryRun(t, scriptPath(t), opts{args: []string{"--series", "2025.1", "--features", "dns,-swift"}}))
	contains(t, "stderr", r.stderr, "-swift has no effect without core")
}

func TestLB(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := must(t, f.dryRun(t, scriptPath(t), opts{args: []string{"--series", "2025.1", "--features", "core,net,lb"}}))
	contains(t, "local.conf", r.conf,
		"enable_plugin octavia "+f.url("openstack/octavia")+" stable/2025.1",
		"enable_plugin ovn-octavia-provider "+f.url("openstack/ovn-octavia-provider")+" stable/2025.1",
		"enable_service octavia o-api o-hk o-da", "disable_service o-cw o-hm",
		"OCTAVIA_NODE=api", "DISABLE_AMP_IMAGE_BUILD=True",
		`OCTAVIA_PROVIDER_DRIVERS="ovn:Octavia OVN driver."`, "OCTAVIA_PROVIDER_AGENTS=ovn",
		"[[post-config|/etc/octavia/octavia.conf]]\n[api_settings]\ndefault_provider_driver = ovn",
	)
	lacks(t, "local.conf", r.conf, "amphora", "OCTAVIA_PROVIDER_DRIVERS=ovn")
	// The octavia section is the last one: nothing may follow it.
	if !strings.HasSuffix(strings.TrimSpace(r.conf), "default_provider_driver = ovn") {
		t.Errorf("post-config for octavia is not last:\n%s", r.conf)
	}
	m := refsMap(t, r.refs)
	if m["octavia"][0] != "stable/2025.1" || m["ovn-octavia-provider"][1] != f.sha["openstack/ovn-octavia-provider@stable/2025.1"] {
		t.Errorf("octavia refs: %v", m)
	}

	for name, args := range map[string][]string{
		"OVS series":   {"--series", "2024.1", "--features", "core,lb"},
		"without core": {"--series", "2025.1", "--features", "net,lb"},
	} {
		r := f.dryRun(t, scriptPath(t), opts{args: args})
		if r.rc == 0 || !strings.Contains(r.stderr, "feature lb needs") {
			t.Errorf("%s: rc=%d stderr=%s", name, r.rc, r.stderr)
		}
	}
}

func TestParameters(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := must(t, f.dryRun(t, scriptPath(t), opts{
		args: []string{"--series", "2025.1", "--features", "core", "--public-range", "172.24.8.0/24", "--volume-size", "20G", "--host-ip", "192.0.2.10", "--pip-index", "https://pypi.example.invalid/simple"},
	}))
	contains(t, "local.conf", r.conf, "FLOATING_RANGE=172.24.8.0/24", "VOLUME_BACKING_FILE_SIZE=20G", "HOST_IP=192.0.2.10", "PYPI_ALTERNATIVE_URL=https://pypi.example.invalid/simple")
	lacks(t, "local.conf", r.conf, "LIBVIRT_TYPE", "VOLUME_BACKING_FILE_SIZE=10G")

	// The environment twins.
	r = must(t, f.dryRun(t, scriptPath(t), opts{
		args: []string{"--series", "2025.1", "--features", "core"},
		env:  []string{"PUBLIC_RANGE=172.24.9.0/24", "VOLUME_SIZE=5G", "HOST_IP=192.0.2.11", "PIP_INDEX=http://mirror.example.invalid/simple"},
	}))
	contains(t, "local.conf", r.conf, "FLOATING_RANGE=172.24.9.0/24", "VOLUME_BACKING_FILE_SIZE=5G", "HOST_IP=192.0.2.11", "PYPI_ALTERNATIVE_URL=http://mirror.example.invalid/simple")

	// A second NIC for the public network: by name, and by MAC through sysfs.
	r = must(t, f.dryRun(t, scriptPath(t), opts{
		args: []string{"--series", "2025.1", "--features", "core", "--public-range", "172.24.8.0/27", "--public-interface", "ens4", "--public-gateway", "172.24.8.1", "--floating-pool", "172.24.8.10,172.24.8.30"},
	}))
	contains(t, "public interface", r.conf, "PUBLIC_INTERFACE=ens4", "FLOATING_RANGE=172.24.8.0/27", "PUBLIC_NETWORK_GATEWAY=172.24.8.1",
		"Q_FLOATING_ALLOCATION_POOL=start=172.24.8.10,end=172.24.8.30", "Q_USE_PROVIDERNET_FOR_PUBLIC=True", "Q_USE_PUBLIC_VETH=False", "Q_ASSIGN_GATEWAY_TO_PUBLIC_BRIDGE=False",
		"PUBLIC_PHYSICAL_NETWORK=public", "OVS_BRIDGE_MAPPINGS=public:br-ex", "OVN_BRIDGE_MAPPINGS=public:br-ex")
	lacks(t, "no public interface", must(t, f.dryRun(t, scriptPath(t), opts{args: []string{"--series", "2025.1"}})).conf, "PUBLIC_INTERFACE", "Q_FLOATING_ALLOCATION_POOL")

	sys := t.TempDir()
	if err := os.MkdirAll(filepath.Join(sys, "ens7"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sys, "ens7", "address"), []byte("fa:16:3e:aa:bb:cc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = must(t, f.dryRun(t, scriptPath(t), opts{
		args: []string{"--series", "2025.1", "--public-range", "172.24.8.0/27", "--public-interface", "FA:16:3E:AA:BB:CC"},
		env:  []string{"SYSFS_NET=" + sys},
	}))
	contains(t, "mac", r.conf, "PUBLIC_INTERFACE=ens7")

	// LIBVIRT_TYPE: devstack's own kvm default when there is a KVM device,
	// qemu when there is none, and the environment wins over both.
	r = must(t, f.dryRun(t, scriptPath(t), opts{args: []string{"--series", "2025.1"}, env: []string{"KVM_DEVICE=/nonexistent/kvm"}}))
	contains(t, "no kvm", r.conf, "LIBVIRT_TYPE=qemu")
	r = must(t, f.dryRun(t, scriptPath(t), opts{args: []string{"--series", "2025.1"}, env: []string{"KVM_DEVICE=/nonexistent/kvm", "LIBVIRT_TYPE=kvm"}}))
	contains(t, "forced", r.conf, "LIBVIRT_TYPE=kvm")
	lacks(t, "forced", r.conf, "LIBVIRT_TYPE=qemu")
}

// --tls adds devstack's tls-proxy and, with swift, an https s3token that trusts
// devstack's CA; without it nothing about TLS is written.
func TestTLS(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	base := []string{"--series", "2025.1", "--features", "core", "--host-ip", "192.0.2.10"}
	r := must(t, f.dryRun(t, scriptPath(t), opts{args: append([]string{"--tls"}, base...)}))
	contains(t, "tls", r.conf, "enable_service tls-proxy", "HOST_IP=192.0.2.10", "auth_url = https://$SERVICE_HOST/identity", "cafile = $SSL_BUNDLE_FILE")
	lacks(t, "tls", r.conf, "auth_url = http://")

	// The environment twin.
	r = must(t, f.dryRun(t, scriptPath(t), opts{args: base, env: []string{"TLS_PROXY=true"}}))
	contains(t, "tls env", r.conf, "enable_service tls-proxy")

	// Off: nothing is written, and the swift filter stays on http.
	for name, o := range map[string]opts{
		"default": {args: base},
		"false":   {args: base, env: []string{"TLS_PROXY=false"}},
	} {
		r = must(t, f.dryRun(t, scriptPath(t), o))
		lacks(t, name, r.conf, "tls-proxy", "cafile", "SSL_BUNDLE_FILE")
		contains(t, name, r.conf, "auth_url = http://$SERVICE_HOST/identity")
	}

	// Without swift there is no s3token section to point at https.
	r = must(t, f.dryRun(t, scriptPath(t), opts{args: []string{"--tls", "--series", "2025.1", "--features", "core,-swift"}}))
	contains(t, "tls no swift", r.conf, "enable_service tls-proxy")
	lacks(t, "tls no swift", r.conf, "s3token", "cafile")
}

func TestPasswordsAndSecrets(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const (
		pw   = "Zq7x9vPassWord1"
		hash = "9f8e7d6c5b4a3Hash"
		tok  = "tokSecret42"
	)
	r := must(t, f.dryRun(t, scriptPath(t), opts{
		args: []string{"--series", "2025.1", "--features", "core", "--pip-index", "https://ci:" + tok + "@pypi.example.invalid/simple"},
		env: []string{
			"DEVSTACK_ADMIN_PASSWORD=" + pw, "DEVSTACK_DATABASE_PASSWORD=" + pw, "DEVSTACK_RABBIT_PASSWORD=" + pw,
			"DEVSTACK_SERVICE_PASSWORD=" + pw, "DEVSTACK_SWIFT_HASH=" + hash,
		},
	}))
	for what, text := range map[string]string{"local.conf": r.conf, "stdout": r.stdout, "stderr": r.stderr} {
		lacks(t, what, text, pw, hash, tok)
	}
	contains(t, "local.conf", r.conf, "ADMIN_PASSWORD=<redacted>", "SWIFT_HASH=<redacted>", "password = <redacted>", "PYPI_ALTERNATIVE_URL=https://***@pypi.example.invalid/simple")

	// A repository credential in the refs file reaches neither log nor error.
	r = f.dryRun(t, scriptPath(t), opts{
		args:  []string{"--series", "2025.1", "--refs-file", "r.txt"},
		files: map[string]string{"r.txt": "nova=https://ci:" + tok + "@127.0.0.1:1/openstack/nova@main\n"},
	})
	if r.rc == 0 {
		t.Fatal("an unreachable repository must stop the run")
	}
	lacks(t, "stderr", r.stderr, tok)
	lacks(t, "stdout", r.stdout, tok)
}

func TestRejectedInput(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	nova := f.url("forks/nova")
	sha := f.sha["forks/nova@my-branch"]
	ref := func(body string) opts {
		return opts{args: []string{"--series", "2025.1", "--refs-file", "r.txt"}, files: map[string]string{"r.txt": body}}
	}
	for name, tc := range map[string]struct {
		o    opts
		want string
	}{
		"unknown feature":         {opts{args: []string{"--series", "2025.1", "--features", "core,gpu"}}, "unknown feature"},
		"unknown exclusion":       {opts{args: []string{"--series", "2025.1", "--features", "core,-nova"}}, "unknown exclusion"},
		"flag without value":      {opts{args: []string{"--series", "2025.1", "--host-ip"}}, "needs a value"},
		"bad host ip":             {opts{args: []string{"--series", "2025.1", "--host-ip", "10.0.0.1;rm"}}, "invalid --host-ip"},
		"bad range":               {opts{args: []string{"--series", "2025.1", "--public-range", "10.0.0.0"}}, "invalid --public-range"},
		"interface without range": {opts{args: []string{"--series", "2025.1", "--public-interface", "ens4"}}, "needs --public-range"},
		"bad interface":           {opts{args: []string{"--series", "2025.1", "--public-range", "10.0.0.0/27", "--public-interface", "e;x"}}, "invalid --public-interface"},
		"bad gateway":             {opts{args: []string{"--series", "2025.1", "--public-gateway", "10.0.0"}}, "invalid --public-gateway"},
		"bad pool":                {opts{args: []string{"--series", "2025.1", "--floating-pool", "10.0.0.5"}}, "invalid --floating-pool"},
		"bad volume size":         {opts{args: []string{"--series", "2025.1", "--volume-size", "10 G"}}, "invalid --volume-size"},
		"bad pip index":           {opts{args: []string{"--series", "2025.1", "--pip-index", "ftp://x/y"}}, "invalid --pip-index"},
		"bad git base":            {opts{args: []string{"--series", "2025.1", "--git-base", "https://h/$(id)"}}, "invalid --git-base"},
		"bad tls proxy":           {opts{args: []string{"--series", "2025.1"}, env: []string{"TLS_PROXY=yes"}}, "invalid TLS_PROXY"},
		"bad libs":                {opts{args: []string{"--series", "2025.1"}, env: []string{"LIBS_FROM_GIT=a;b"}}, "invalid LIBS_FROM_GIT"},
		"bad libvirt type":        {opts{args: []string{"--series", "2025.1"}, env: []string{"LIBVIRT_TYPE=xen"}}, "invalid LIBVIRT_TYPE"},
		"password with shell":     {opts{args: []string{"--series", "2025.1"}, env: []string{"DEVSTACK_ADMIN_PASSWORD=a$(id)"}}, "invalid DEVSTACK_ADMIN_PASSWORD"},
		"missing refs file":       {opts{args: []string{"--series", "2025.1", "--refs-file", "none.txt"}}, "not a readable file"},
		"no separator":            {ref("nova " + nova + "@x\n"), "refs file line 1"},
		"no ref":                  {ref("nova=" + nova + "\n"), "expected url@ref"},
		"duplicate":               {ref("nova=" + nova + "@my-branch\nnova=" + nova + "@v1.0\n"), "line 2: nova is listed twice"},
		"url with a space":        {ref("nova=" + nova + " x@my-branch\n"), "line 1"},
		"url with backtick":       {ref("nova=" + f.base + "/`id`@my-branch\n"), "invalid repository URL"},
		"ref with a dollar":       {ref("nova=" + nova + "@$HOME\n"), "invalid ref"},
		"missing ref upstream":    {ref("nova=" + nova + "@no-such\n"), "ref no-such not found"},
		"short sha":               {ref("nova=" + nova + "@" + sha[:12] + "\n"), "40-digit"},
		"absent sha":              {ref("nova=" + nova + "@" + strings.Repeat("0", 40) + "\n"), "cannot be fetched"},
		"unreadable repo":         {ref("nova=" + f.base + "/none@main\n"), "cannot read the repository"},
		"unknown library":         {opts{args: []string{"--series", "2025.1", "--refs-file", "r.txt"}, env: []string{"LIBS_FROM_GIT=oslo.nothing"}, files: map[string]string{"r.txt": "oslo.nothing=" + nova + "@my-branch\n"}}, "not one devstack's stackrc"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := f.dryRun(t, scriptPath(t), tc.o)
			if r.rc == 0 {
				t.Fatalf("accepted:\n%s", r.stdout)
			}
			contains(t, "stderr", r.stderr, tc.want)
			lacks(t, "stderr", r.stderr, "a$(id)", "`id`")
		})
	}
}

func TestCommitRef(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sha := f.sha["forks/nova@my-branch"]
	r := must(t, f.dryRun(t, scriptPath(t), opts{
		args:  []string{"--series", "2025.1", "--refs-file", "r.txt"},
		files: map[string]string{"r.txt": "nova=" + f.url("forks/nova") + "@" + sha + "\nneutron=" + f.url("forks/nova") + "@v1.0\n"},
	}))
	contains(t, "local.conf", r.conf, "NOVA_BRANCH="+sha, "NEUTRON_BRANCH=v1.0", "enable_plugin neutron "+f.url("forks/nova")+" v1.0")
	m := refsMap(t, r.refs)
	if m["nova"] != [2]string{sha, sha} || m["neutron"] != [2]string{"v1.0", f.sha["forks/nova@v1.0"]} {
		t.Errorf("refs: %v", m)
	}
}
