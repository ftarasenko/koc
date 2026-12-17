// Package gitlabtest is a fake GitLab for tests: the REST v4 calls koc's gitlab
// package makes, plus real git smart-HTTP served by "git http-backend" over
// bare repositories in a temporary directory. Its answers follow what GitLab
// 18.2 and 19.2 return for the same calls: 404 for a missing project, hidden
// variables with a null value, 400 for a duplicate variable, 409 for a
// duplicate protection rule, X-Next-Page pagination, and the default branch
// protected with the instance defaults (Maintainers push and merge) when it
// first appears.
package gitlabtest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: httpoxy affects Go < 1.6.3 only; this serves a test fake
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab"
)

// Server is a running fake instance.
type Server struct {
	*httptest.Server
	Token   string
	Version string

	t        testing.TB
	root     string // bare repositories live here as <full path>.git
	mu       sync.Mutex
	nextID   int
	ns       map[string]*gitlab.Namespace
	projects map[int]*Project
	users    map[string]*gitlab.User
	keys     []*gitlab.DeployKey // instance-wide deploy key records
	// Requests counts calls by "METHOD path-pattern", for asserting what was written.
	Requests              map[string]int
	FailScheduleVariables int
	GroupVariables        map[string][]gitlab.Variable
	InstanceVariables     []gitlab.Variable
}

// Project is a fake project and everything hanging off it.
type Project struct {
	ID             int
	Name, Path     string
	Namespace      string
	DefaultBranch  string
	Attrs          map[string]any
	Variables      []gitlab.Variable
	Protected      []gitlab.ProtectedBranch
	ProtectedTags  []gitlab.ProtectedTag
	Schedules      []gitlab.Schedule
	DeployKeys     []int // IDs into the instance records
	Hooks          []gitlab.Hook
	Members        []gitlab.Member
	OpenMRs        int
	OpenMRBranches []string
	// LFS is the project's LFS store, sha256 hex → content.
	LFS           map[string][]byte
	autoProtected bool
	// postReceive is the default branch a first push's worker will still apply.
	postReceive string
}

// FullPath is namespace/path.
func (p *Project) FullPath() string { return p.Namespace + "/" + p.Path }

// New starts a fake with the given version and an admin token.
func New(t testing.TB, version string) *Server {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	backend, err := exec.CommandContext(t.Context(), gitPath(), "--exec-path").Output() //nolint:gosec // G204: the resolved git binary, a fixed argument
	if err != nil {
		t.Skipf("git http-backend unavailable: %v", err)
	}
	backendPath := filepath.Join(strings.TrimSpace(string(backend)), "git-http-backend")
	if runtime.GOOS == "windows" {
		backendPath += ".exe"
	}
	if info, err := os.Stat(backendPath); err != nil || info.IsDir() {
		t.Skip("git http-backend not available")
	}
	s := &Server{
		Token: "glpat-test-" + strconv.Itoa(os.Getpid()), Version: version, t: t, root: t.TempDir(), nextID: 100,
		ns: map[string]*gitlab.Namespace{}, projects: map[int]*Project{}, users: map[string]*gitlab.User{},
		Requests: map[string]int{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	s.AddUser("root", "active")
	return s
}

// Config is a client config for this fake.
func (s *Server) Config() gitlab.Config { return gitlab.Config{URL: s.URL, Token: s.Token} }

func (s *Server) id() int { s.nextID++; return s.nextID }

// AddNamespace creates a group.
func (s *Server) AddNamespace(fullPath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ns[fullPath] = &gitlab.Namespace{ID: s.id(), FullPath: fullPath, Kind: "group"}
}

// AddUser creates a user in the given state ("active", "blocked", ...).
func (s *Server) AddUser(username, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[username] = &gitlab.User{ID: s.id(), Username: username, State: state}
}

// AddProject creates a project with an empty repository in an existing group.
func (s *Server) AddProject(namespace, path string, attrs map[string]any) *Project {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.createProject(namespace, path, path, attrs)
	if err != nil {
		s.t.Fatal(err)
	}
	return p
}

// Project returns the project at a full path, nil if none.
func (s *Server) Project(fullPath string) *Project {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byPath(fullPath)
}

func (s *Server) byPath(fullPath string) *Project {
	for _, p := range s.projects {
		if p.FullPath() == fullPath {
			return p
		}
	}
	return nil
}

// safeName is what a project path may hold in the fake: no separator, no traversal.
var safeName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func (s *Server) createProject(namespace, name, path string, attrs map[string]any) (*Project, error) {
	if _, ok := s.ns[namespace]; !ok {
		return nil, fmt.Errorf("no namespace %s", namespace)
	}
	if !safeName.MatchString(path) || path == "." || path == ".." {
		return nil, fmt.Errorf("bad project path %q", path)
	}
	p := &Project{ID: s.id(), Name: name, Path: path, Namespace: namespace, Attrs: map[string]any{"visibility": "private", "repository_access_level": "enabled"}}
	for k, v := range attrs {
		p.Attrs[k] = v
	}
	dir := s.repoDir(p)
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		return nil, err
	}
	if out, err := gitCmd("init", "--quiet", "--bare", dir).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("git init: %w: %s", err, out)
	}
	// GitLab accepts push options (ci.skip); plain git refuses them unless told to.
	for _, kv := range [][2]string{{"http.receivepack", "true"}, {"receive.advertisePushOptions", "true"}} {
		if out, err := gitCmd("--git-dir", dir, "config", kv[0], kv[1]).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("git config: %w: %s", err, out)
		}
	}
	if b, ok := p.Attrs["default_branch"].(string); ok && b != "" {
		delete(p.Attrs, "default_branch")
		if _, err := s.git(p, "symbolic-ref", "HEAD", "refs/heads/"+b); err != nil {
			return nil, err
		}
	}
	s.projects[p.ID] = p
	return p, nil
}

func (s *Server) repoDir(p *Project) string { return filepath.Join(s.root, p.FullPath()+".git") }

// SetAtomicPush controls whether the repository advertises atomic receive support.
func (s *Server) SetAtomicPush(p *Project, enabled bool) {
	s.t.Helper()
	if _, err := s.git(p, "config", "receive.advertiseAtomic", strconv.FormatBool(enabled)); err != nil {
		s.t.Fatal(err)
	}
}

// gitCmd is the one place the fake starts git; its arguments come from tests.
func gitCmd(args ...string) *exec.Cmd {
	return exec.CommandContext(context.Background(), gitPath(), args...) //nolint:gosec // G204: the resolved git binary, arguments built by the fake
}

// git runs a git command in a project's bare repository.
func (s *Server) git(p *Project, args ...string) (string, error) {
	cmd := gitCmd(append([]string{"--git-dir", s.repoDir(p)}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=koc test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=koc test", "GIT_COMMITTER_EMAIL=test@example.com")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, errb.String())
	}
	return strings.TrimSpace(out.String()), nil
}

// Commit writes files on top of branch (creating it) and returns the commit.
func (s *Server) Commit(p *Project, branch string, files map[string]string, message string) string {
	s.t.Helper()
	var entries []string
	parent, _ := s.git(p, "rev-parse", "--verify", "-q", "refs/heads/"+branch)
	existing := map[string]string{}
	if parent != "" {
		ls, err := s.git(p, "ls-tree", "-r", parent)
		if err != nil {
			s.t.Fatal(err)
		}
		for _, line := range strings.Split(ls, "\n") {
			if f := strings.SplitN(line, "\t", 2); len(f) == 2 {
				existing[f[1]] = f[0]
			}
		}
	}
	for name, content := range files {
		cmd := gitCmd("--git-dir", s.repoDir(p), "hash-object", "-w", "--stdin")
		cmd.Stdin = strings.NewReader(content)
		out, err := cmd.Output()
		if err != nil {
			s.t.Fatal(err)
		}
		existing[name] = "100644 blob " + strings.TrimSpace(string(out))
	}
	names := make([]string, 0, len(existing))
	for n := range existing {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if strings.Contains(n, "/") {
			s.t.Fatalf("gitlabtest.Commit writes top-level files only, got %q", n)
		}
		entries = append(entries, existing[n]+"\t"+n)
	}
	mk := gitCmd("--git-dir", s.repoDir(p), "mktree")
	mk.Stdin = strings.NewReader(strings.Join(entries, "\n") + "\n")
	tree, err := mk.Output()
	if err != nil {
		s.t.Fatal(err)
	}
	args := []string{"commit-tree", strings.TrimSpace(string(tree)), "-m", message}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	sha, err := s.git(p, args...)
	if err != nil {
		s.t.Fatal(err)
	}
	if _, err := s.git(p, "update-ref", "refs/heads/"+branch, sha); err != nil {
		s.t.Fatal(err)
	}
	return sha
}

// Tag points a lightweight tag at a commit.
func (s *Server) Tag(p *Project, name, sha string) {
	s.t.Helper()
	if _, err := s.git(p, "update-ref", "refs/tags/"+name, sha); err != nil {
		s.t.Fatal(err)
	}
}

// Ref returns the object a ref points at, "" when it does not exist.
func (s *Server) Ref(p *Project, ref string) string {
	sha, _ := s.git(p, "rev-parse", "--verify", "-q", ref)
	return sha
}

// AddDeployKey records a key instance-wide and enables it on p.
func (s *Server) AddDeployKey(p *Project, title, key string, canPush bool) *gitlab.DeployKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := &gitlab.DeployKey{ID: s.id(), Title: title, Key: key, CanPush: canPush}
	s.keys = append(s.keys, k)
	p.DeployKeys = append(p.DeployKeys, k.ID)
	return k
}

// DeployKey is the instance record of key id.
func (s *Server) DeployKey(id int) *gitlab.DeployKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.keys {
		if k.ID == id {
			return k
		}
	}
	return nil
}

func (s *Server) authorized(r *http.Request) bool {
	if r.Header.Get("Authorization") == "Bearer "+s.Token || r.Header.Get("Private-Token") == s.Token {
		return true
	}
	if user, pass, ok := r.BasicAuth(); ok && user != "" && pass == s.Token {
		return true
	}
	return false
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="GitLab"`)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "401 Unauthorized"})
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/api/v4/"); ok {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.api(w, r, rest) //nolint:contextcheck // the fake runs git to completion whatever the request does
		s.runPostReceive()
		return
	}
	if s.serveLFS(w, r) {
		return
	}
	s.serveGit(w, r)
}

// serveGit hands a smart-HTTP request to git http-backend. Pushing settles
// the default branch afterwards, the way GitLab does on a first push.
func (s *Server) serveGit(w http.ResponseWriter, r *http.Request) {
	h := &cgi.Handler{
		Path: gitPath(),
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + s.root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=koc-test"},
	}
	h.ServeHTTP(w, r)
	if strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
		s.mu.Lock()
		defer s.mu.Unlock()
		full := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), ".git/git-receive-pack")
		if p := s.byPath(full); p != nil && p.DefaultBranch == "" && !p.autoProtected {
			p.postReceive = s.firstPushDefault(p) //nolint:contextcheck // the fake runs git to completion whatever the request does
		}
	}
}

func gitPath() string {
	p, err := exec.LookPath("git")
	if err != nil {
		return "git"
	}
	return p
}

// settleDefault mirrors GitLab on a first push: the default branch becomes the
// one HEAD names, else "master" or the first branch, protected with the instance defaults.
func (s *Server) settleDefault(p *Project) {
	if p.DefaultBranch != "" {
		return
	}
	if b := s.firstPushDefault(p); b != "" {
		s.applyDefault(p, b)
	}
}

func (s *Server) firstPushDefault(p *Project) string {
	out, err := s.git(p, "for-each-ref", "--format=%(refname:short)", "refs/heads")
	if err != nil || out == "" {
		return ""
	}
	branches := strings.Split(out, "\n")
	head, _ := s.git(p, "symbolic-ref", "--short", "HEAD")
	if slices.Contains(branches, head) {
		return head
	}
	if slices.Contains(branches, "master") {
		return "master"
	}
	return branches[0]
}

func (s *Server) applyDefault(p *Project, branch string) {
	p.DefaultBranch = branch
	if !p.autoProtected && !hasProtection(p, branch) {
		p.Protected = append(p.Protected, gitlab.ProtectedBranch{
			ID: s.id(), Name: branch,
			PushAccessLevels:  []gitlab.AccessLevel{{AccessLevel: 40}},
			MergeAccessLevels: []gitlab.AccessLevel{{AccessLevel: 40}},
		})
	}
	p.autoProtected = true
}

// runPostReceive applies first-push workers after the API request that follows
// the push: GitLab runs them later and resets HEAD to the branch they saw then.
func (s *Server) runPostReceive() {
	for _, p := range s.projects {
		if p.postReceive != "" {
			s.applyDefault(p, p.postReceive)
			p.postReceive = ""
		}
	}
}

func hasProtection(p *Project, name string) bool {
	for _, b := range p.Protected {
		if b.Name == name {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func notFound(w http.ResponseWriter, what string) {
	writeJSON(w, http.StatusNotFound, map[string]any{"message": "404 " + what + " Not Found"})
}

// page answers a list with GitLab's offset pagination.
func page[T any](w http.ResponseWriter, r *http.Request, all []T) {
	per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if per <= 0 {
		per = 20
	}
	pg, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if pg <= 0 {
		pg = 1
	}
	start := min((pg-1)*per, len(all))
	end := min(start+per, len(all))
	w.Header().Set("X-Total", strconv.Itoa(len(all)))
	if end < len(all) {
		w.Header().Set("X-Next-Page", strconv.Itoa(pg+1))
	}
	out := all[start:end]
	if out == nil {
		out = []T{}
	}
	writeJSON(w, http.StatusOK, out)
}

func decode(r *http.Request) map[string]any {
	body := map[string]any{}
	data, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(data, &body)
	return body
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func boolean(m map[string]any, k string) bool {
	b, _ := m[k].(bool)
	return b
}

func num(m map[string]any, k string) int {
	f, _ := m[k].(float64)
	return int(f)
}

// BasicToken returns the Authorization header value git sends for a token.
func BasicToken(token string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+token))
}

func unescape(s string) string {
	u, err := url.PathUnescape(s)
	if err != nil {
		return s
	}
	return u
}
