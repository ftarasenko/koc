package gitlab

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Git runs the git binary against GitLab smart HTTP; the token travels in GIT_CONFIG_* env
// variables, never in the argument list or a config file.
type Git struct {
	Bin   string // default "git"
	Debug bool
}

// Remote is one repository URL and the instance settings to reach it.
type Remote struct {
	URL string
	Cfg Config
}

// GitRemote returns the remote of a project on the instance c talks to.
func (c *Client) GitRemote(p *Project) Remote {
	u := p.HTTPURLToRepo
	if u == "" {
		u = c.cfg.URL + "/" + p.PathWithNamespace + ".git"
	}
	return Remote{URL: u, Cfg: c.cfg}
}

func validateRepoURL(origin, remote string) error {
	base, err := url.Parse(origin)
	if err != nil {
		return errors.New("invalid GitLab origin")
	}
	u, err := url.Parse(remote)
	if err != nil || u.User != nil || u.Host == "" ||
		(u.Scheme != "http" && u.Scheme != "https") ||
		!strings.EqualFold(u.Host, base.Host) || !strings.EqualFold(u.Scheme, base.Scheme) {
		return errors.New("repository URL must use the configured GitLab origin and contain no userinfo")
	}
	return nil
}

// RefUpdate is one ref a push writes.
type RefUpdate struct {
	Ref         string
	Force       bool
	ExpectedSHA string
}

func (g Git) bin() string {
	if g.Bin == "" {
		return "git"
	}
	return g.Bin
}

// run executes git with r's credentials (when r is not nil) in dir.
func (g Git) run(ctx context.Context, dir string, r *Remote, args ...string) ([]byte, error) {
	return g.exec(ctx, dir, r, nil, args...)
}

// runInput executes a local git command that reads stdin.
func (g Git) runInput(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	return g.exec(ctx, dir, nil, stdin, args...)
}

func (g Git) exec(ctx context.Context, dir string, r *Remote, stdin []byte, args ...string) ([]byte, error) {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS=")
	if systemConfigUnreadable() {
		env = append(env, "GIT_CONFIG_NOSYSTEM=1")
	}
	var cleanup func()
	if r != nil {
		if err := validateRepoURL(r.Cfg.URL, r.URL); err != nil {
			return nil, err
		}
		var err error
		var extra []string
		extra, cleanup, err = remoteEnv(r.Cfg)
		if err != nil {
			return nil, err
		}
		env = append(env, extra...)
	}
	if cleanup != nil {
		defer cleanup()
	}
	full := append([]string{"-c", "credential.helper="}, args...)
	cmd := exec.CommandContext(ctx, g.bin(), full...) //nolint:gosec // G204: the git binary, arguments built here; refs and URLs come from GitLab answers
	cmd.Dir = dir
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if g.Debug {
		fmt.Fprintf(os.Stderr, "git: %s\n", strings.Join(args, " "))
	}
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), &GitError{Args: args, Err: err, Stderr: strings.TrimSpace(stderr.String())}
	}
	return stdout.Bytes(), nil
}

// systemConfigPath is where distribution builds of git read their system config.
var systemConfigPath = "/etc/gitconfig"

var warnedSystemConfig bool

// systemConfigUnreadable: git refuses to run when it cannot read its system config, which the
// ks2026.1 installer leaves root:root 0640 on the LCM node.
func systemConfigUnreadable() bool {
	f, err := os.Open(systemConfigPath)
	if err == nil {
		_ = f.Close()
		return false
	}
	if !errors.Is(err, os.ErrPermission) {
		return false
	}
	if !warnedSystemConfig {
		warnedSystemConfig = true
		fmt.Fprintf(os.Stderr, "WARNING: %s is not readable; running git without the system config\n", systemConfigPath)
	}
	return true
}

// GitError is a failed git invocation.
type GitError struct {
	Args   []string
	Err    error
	Stderr string
}

func (e *GitError) Error() string {
	return fmt.Sprintf("git %s: %v", e.Args[0], e.Err)
}

func (e *GitError) Unwrap() error { return e.Err }

func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// remoteEnv builds the GIT_CONFIG_* variables carrying cfg's token and TLS
// policy. A CA bundle is written to a temporary file that cleanup removes.
func remoteEnv(cfg Config) ([]string, func(), error) {
	auth := base64.StdEncoding.EncodeToString([]byte("oauth2:" + cfg.Token))
	kv := [][2]string{{"http.extraHeader", "Authorization: Basic " + auth}, {"http.followRedirects", "false"}}
	cleanup := func() {}
	switch {
	case cfg.Insecure:
		kv = append(kv, [2]string{"http.sslVerify", "false"})
	case len(cfg.CACertPEM) > 0:
		f, err := os.CreateTemp("", "koc-gitlab-ca-*.pem")
		if err != nil {
			return nil, nil, err
		}
		if _, err := f.Write(cfg.CACertPEM); err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
			return nil, nil, err
		}
		_ = f.Close()
		kv = append(kv, [2]string{"http.sslCAInfo", f.Name()})
		cleanup = func() { _ = os.Remove(f.Name()) }
	}
	env := []string{"GIT_CONFIG_COUNT=" + strconv.Itoa(len(kv))}
	for i, p := range kv {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, p[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, p[1]))
	}
	return env, cleanup, nil
}

// parseRefs reads "<sha> <ref>" lines (tab or space separated).
func parseRefs(out []byte) map[string]string {
	refs := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if i := strings.IndexAny(line, " \t"); i > 0 && i < len(line)-1 {
			refs[line[i+1:]] = line[:i]
		}
	}
	return refs
}

// LsRemote returns the branches and tags of a remote, ref name → object ID.
// An empty repository has none.
func (g Git) LsRemote(ctx context.Context, r Remote) (map[string]string, error) {
	out, err := g.run(ctx, "", &r, "ls-remote", "--refs", r.URL, "refs/heads/*", "refs/tags/*")
	if err != nil {
		return nil, err
	}
	return parseRefs(out), nil
}

// Mirror clones r as a bare mirror into dir, which must not exist.
func (g Git) Mirror(ctx context.Context, r Remote, dir string) error {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	_, err = g.run(ctx, filepath.Dir(absolute), &r, "clone", "--mirror", "--quiet", r.URL, absolute)
	return err
}

// LocalRefs returns the branches and tags of a local repository.
func (g Git) LocalRefs(ctx context.Context, dir string) (map[string]string, error) {
	out, err := g.run(ctx, dir, nil, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags")
	if err != nil {
		return nil, err
	}
	return parseRefs(out), nil
}

// IsAncestor reports whether commit a is an ancestor of b in dir. An object dir
// does not have is not an ancestor of anything there.
func (g Git) IsAncestor(ctx context.Context, dir, a, b string) (bool, error) {
	if _, err := g.run(ctx, dir, nil, "cat-file", "-e", a+"^{commit}"); err != nil {
		return false, nil //nolint:nilerr // a missing object answers the question
	}
	_, err := g.run(ctx, dir, nil, "merge-base", "--is-ancestor", a, b)
	switch {
	case err == nil:
		return true, nil
	case exitCode(err) == 1:
		return false, nil
	default:
		return false, err
	}
}

// Push updates all refs atomically, using explicit leases for forced updates.
func (g Git) Push(ctx context.Context, dir string, r Remote, refs []RefUpdate) error {
	if len(refs) == 0 {
		return nil
	}
	args := []string{"push", "--atomic", "--porcelain", "-o", "ci.skip"}
	for _, u := range refs {
		if u.Force {
			if u.ExpectedSHA == "" {
				return errors.New("forced update requires the observed destination SHA")
			}
			args = append(args, "--force-with-lease="+u.Ref+":"+u.ExpectedSHA)
		}
	}
	args = append(args, r.URL)
	for _, u := range refs {
		spec := u.Ref + ":" + u.Ref
		args = append(args, spec)
	}
	_, err := g.run(ctx, dir, &r, args...)
	return err
}

// GrepFiles lists the files at rev that contain the fixed string s.
func (g Git) GrepFiles(ctx context.Context, dir, rev, s string) ([]string, error) {
	out, err := g.run(ctx, dir, nil, "grep", "-l", "-I", "-F", "-e", s, rev, "--")
	if err != nil {
		if exitCode(err) == 1 {
			return nil, nil
		}
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			files = append(files, strings.TrimPrefix(line, rev+":"))
		}
	}
	return files, nil
}

// Show returns the content of path at rev, and false when it is not there.
func (g Git) Show(ctx context.Context, dir, rev, path string) ([]byte, bool, error) {
	// ls-tree prints nothing for a missing path; show alone exits 128 for that and for real failures alike.
	ls, err := g.run(ctx, dir, nil, "ls-tree", "--name-only", rev, "--", path)
	if err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(string(ls)) == "" {
		return nil, false, nil
	}
	out, err := g.run(ctx, dir, nil, "show", rev+":"+path)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}
