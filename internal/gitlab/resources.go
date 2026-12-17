package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Project is the subset of a project koc reads by name. Attrs holds the full
// answer, so settings can be carried over without a struct field for each.
type Project struct {
	ID                int            `json:"id"`
	Name              string         `json:"name"`
	Path              string         `json:"path"`
	PathWithNamespace string         `json:"path_with_namespace"`
	DefaultBranch     string         `json:"default_branch"`
	HTTPURLToRepo     string         `json:"http_url_to_repo"`
	Attrs             map[string]any `json:"-"`
}

// Namespace is a group or user namespace.
type Namespace struct {
	ID       int    `json:"id"`
	FullPath string `json:"full_path"`
	Kind     string `json:"kind"`
}

// Variable is a project CI/CD variable. Value is nil for a hidden variable,
// which GitLab never returns.
type Variable struct {
	Key              string  `json:"key"`
	Value            *string `json:"value"`
	VariableType     string  `json:"variable_type"`
	Protected        bool    `json:"protected"`
	Masked           bool    `json:"masked"`
	Hidden           bool    `json:"hidden"`
	Raw              bool    `json:"raw"`
	EnvironmentScope string  `json:"environment_scope"`
	Description      *string `json:"description"`
}

// AccessLevel is one allow-list entry; only role entries (no user, group or deploy key)
// carry over between instances.
type AccessLevel struct {
	ID          int  `json:"id,omitempty"`
	AccessLevel int  `json:"access_level"`
	UserID      *int `json:"user_id"`
	GroupID     *int `json:"group_id"`
	DeployKeyID *int `json:"deploy_key_id"`
}

// ProtectedBranch is a branch protection rule (name may be a wildcard).
type ProtectedBranch struct {
	ID                        int           `json:"id"`
	Name                      string        `json:"name"`
	PushAccessLevels          []AccessLevel `json:"push_access_levels"`
	MergeAccessLevels         []AccessLevel `json:"merge_access_levels"`
	UnprotectAccessLevels     []AccessLevel `json:"unprotect_access_levels"`
	AllowForcePush            bool          `json:"allow_force_push"`
	CodeOwnerApprovalRequired bool          `json:"code_owner_approval_required"`
}

// ProtectedTag is a tag protection rule.
type ProtectedTag struct {
	Name               string        `json:"name"`
	CreateAccessLevels []AccessLevel `json:"create_access_levels"`
}

// ScheduleVariable is a variable of a pipeline schedule.
type ScheduleVariable struct {
	Key          string `json:"key"`
	Value        string `json:"value"`
	VariableType string `json:"variable_type"`
}

// ScheduleInput is a typed JSON input passed to a scheduled pipeline.
type ScheduleInput struct {
	Name  string          `json:"name"`
	Value json.RawMessage `json:"value"`
}

// Schedule is a pipeline schedule.
type Schedule struct {
	ID           int                `json:"id"`
	Description  string             `json:"description"`
	Ref          string             `json:"ref"`
	Cron         string             `json:"cron"`
	CronTimezone string             `json:"cron_timezone"`
	Active       bool               `json:"active"`
	Variables    []ScheduleVariable `json:"variables"`
	Inputs       []ScheduleInput    `json:"inputs,omitempty"`
}

// DeployKey is a deploy key as enabled on a project.
type DeployKey struct {
	ID        int     `json:"id"`
	Title     string  `json:"title"`
	Key       string  `json:"key"`
	CanPush   bool    `json:"can_push"`
	ExpiresAt *string `json:"expires_at,omitempty"`
}

// Hook is a project webhook.
type Hook struct {
	ID  int    `json:"id"`
	URL string `json:"url"`
}

// Member is a project member.
type Member struct {
	ID          int     `json:"id"`
	Username    string  `json:"username"`
	State       string  `json:"state"`
	AccessLevel int     `json:"access_level"`
	ExpiresAt   *string `json:"expires_at,omitempty"`
}

// User is an instance user.
type User struct {
	ID       int    `json:"id"`
	Username string `json:"username"`
	State    string `json:"state"`
}

// Version returns the instance version string, e.g. "18.2.8" or "19.2.9-ee".
func (c *Client) Version(ctx context.Context) (string, error) {
	var v struct {
		Version string `json:"version"`
	}
	if _, err := c.do(ctx, http.MethodGet, "version", nil, &v); err != nil {
		return "", err
	}
	return v.Version, nil
}

// Project reads a project by ID or full path. A missing one wraps ErrNotFound.
func (c *Client) Project(ctx context.Context, idOrPath string) (*Project, error) {
	var attrs map[string]any
	if _, err := c.do(ctx, http.MethodGet, "projects/"+PathID(idOrPath), nil, &attrs); err != nil {
		return nil, err
	}
	return projectFrom(attrs)
}

func projectFrom(attrs map[string]any) (*Project, error) {
	p := &Project{Attrs: attrs}
	id, ok := attrs["id"].(float64)
	if !ok {
		return nil, fmt.Errorf("gitlab project answer has no id")
	}
	p.ID = int(id)
	p.Name, _ = attrs["name"].(string)
	p.Path, _ = attrs["path"].(string)
	p.PathWithNamespace, _ = attrs["path_with_namespace"].(string)
	p.DefaultBranch, _ = attrs["default_branch"].(string)
	p.HTTPURLToRepo, _ = attrs["http_url_to_repo"].(string)
	return p, nil
}

// CreateProject creates a project from the given attributes.
func (c *Client) CreateProject(ctx context.Context, attrs map[string]any) (*Project, error) {
	var out map[string]any
	if _, err := c.do(ctx, http.MethodPost, "projects", attrs, &out); err != nil {
		return nil, err
	}
	return projectFrom(out)
}

// UpdateProject changes project settings.
func (c *Client) UpdateProject(ctx context.Context, id int, attrs map[string]any) error {
	_, err := c.do(ctx, http.MethodPut, "projects/"+strconv.Itoa(id), attrs, nil)
	return err
}

// Namespace reads a namespace by full path.
func (c *Client) Namespace(ctx context.Context, fullPath string) (*Namespace, error) {
	var ns Namespace
	if _, err := c.do(ctx, http.MethodGet, "namespaces/"+PathID(fullPath), nil, &ns); err != nil {
		return nil, err
	}
	return &ns, nil
}

// RefExists reports whether a project has a branch or a tag named ref.
func (c *Client) RefExists(ctx context.Context, project, ref string) (bool, error) {
	for _, kind := range []string{"branches", "tags"} {
		_, err := c.do(ctx, http.MethodGet,
			"projects/"+PathID(project)+"/repository/"+kind+"/"+url.PathEscape(ref), nil, nil)
		if err == nil {
			return true, nil
		}
		if !isNotFound(err) {
			return false, err
		}
	}
	return false, nil
}

// VariableKey excludes values from inherited CI variable inventories.
type VariableKey struct {
	Key              string `json:"key"`
	EnvironmentScope string `json:"environment_scope"`
}

// InheritedKeys reads instance variables and every ancestor group of a namespace.
func (c *Client) InheritedKeys(ctx context.Context, namespace string) ([]VariableKey, []string, error) {
	paths := []string{"admin/ci/variables"}
	for namespace != "" {
		paths = append(paths, "groups/"+PathID(namespace)+"/variables")
		i := strings.LastIndexByte(namespace, '/')
		if i < 0 {
			break
		}
		namespace = namespace[:i]
	}
	var keys []VariableKey
	var unavailable []string
	for _, path := range paths {
		items, err := listAll[VariableKey](ctx, c, path)
		if IsStatus(err, http.StatusForbidden) || IsNotFound(err) || IsStatus(err, http.StatusUnauthorized) {
			unavailable = append(unavailable, path)
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		keys = append(keys, items...)
	}
	return keys, unavailable, nil
}

// Variables lists a project's CI/CD variables.
func (c *Client) Variables(ctx context.Context, pid int) ([]Variable, error) {
	return listAll[Variable](ctx, c, projectPath(pid, "variables"))
}

// CreateVariable adds a variable. A hidden one is created masked and hidden,
// which is the only way GitLab sets the hidden flag.
func (c *Client) CreateVariable(ctx context.Context, pid int, v Variable, value string) error {
	body := variableBody(v, value)
	if v.Hidden {
		body["masked_and_hidden"] = true
		body["masked"] = true
	}
	_, err := c.do(ctx, http.MethodPost, projectPath(pid, "variables"), body, nil)
	return err
}

// UpdateVariable rewrites the variable identified by key and environment scope.
func (c *Client) UpdateVariable(ctx context.Context, pid int, v Variable, value string) error {
	path := projectPath(pid, "variables/"+url.PathEscape(v.Key)) +
		"?filter%5Benvironment_scope%5D=" + url.QueryEscape(scopeOf(v))
	body := variableBody(v, value)
	delete(body, "key")
	_, err := c.do(ctx, http.MethodPut, path, body, nil)
	return err
}

func variableBody(v Variable, value string) map[string]any {
	body := map[string]any{
		"key":               v.Key,
		"value":             value,
		"variable_type":     v.VariableType,
		"protected":         v.Protected,
		"masked":            v.Masked,
		"raw":               v.Raw,
		"environment_scope": scopeOf(v),
	}
	body["description"] = ""
	if v.Description != nil {
		body["description"] = *v.Description
	}
	return body
}

func scopeOf(v Variable) string {
	if v.EnvironmentScope == "" {
		return "*"
	}
	return v.EnvironmentScope
}

// ProtectedBranches lists branch protection rules.
func (c *Client) ProtectedBranches(ctx context.Context, pid int) ([]ProtectedBranch, error) {
	return listAll[ProtectedBranch](ctx, c, projectPath(pid, "protected_branches"))
}

// ProtectBranch creates a branch protection rule from role-based levels.
func (c *Client) ProtectBranch(ctx context.Context, pid int, b ProtectedBranch) error {
	if !CanCopyProtection(b) {
		return errors.New("branch protection contains entries requiring manual mapping")
	}
	body := map[string]any{
		"name":                         b.Name,
		"allow_force_push":             b.AllowForcePush,
		"code_owner_approval_required": b.CodeOwnerApprovalRequired,
	}
	if l, ok := roleLevel(b.PushAccessLevels); ok {
		body["push_access_level"] = l
	}
	if l, ok := roleLevel(b.MergeAccessLevels); ok {
		body["merge_access_level"] = l
	}
	if l, ok := roleLevel(b.UnprotectAccessLevels); ok {
		body["unprotect_access_level"] = l
	}
	_, err := c.do(ctx, http.MethodPost, projectPath(pid, "protected_branches"), body, nil)
	return err
}

// UnprotectBranch removes a branch protection rule.
func (c *Client) UnprotectBranch(ctx context.Context, pid int, name string) error {
	_, err := c.do(ctx, http.MethodDelete, projectPath(pid, "protected_branches/"+url.PathEscape(name)), nil, nil)
	return err
}

// SetForcePush toggles allow_force_push on an existing protection rule.
func (c *Client) SetForcePush(ctx context.Context, pid int, name string, allow bool) error {
	_, err := c.do(ctx, http.MethodPatch, projectPath(pid, "protected_branches/"+url.PathEscape(name)),
		map[string]any{"allow_force_push": allow}, nil)
	return err
}

// ProtectedTags lists tag protection rules.
func (c *Client) ProtectedTags(ctx context.Context, pid int) ([]ProtectedTag, error) {
	return listAll[ProtectedTag](ctx, c, projectPath(pid, "protected_tags"))
}

// ProtectTag creates a tag protection rule.
func (c *Client) ProtectTag(ctx context.Context, pid int, t ProtectedTag) error {
	if !CanCopyProtection(ProtectedBranch{PushAccessLevels: t.CreateAccessLevels}) {
		return errors.New("tag protection contains entries requiring manual mapping")
	}
	body := map[string]any{"name": t.Name}
	if l, ok := roleLevel(t.CreateAccessLevels); ok {
		body["create_access_level"] = l
	}
	_, err := c.do(ctx, http.MethodPost, projectPath(pid, "protected_tags"), body, nil)
	return err
}

// roleLevel returns the role-based level of an allow list. GitLab CE keeps one
// role entry per list; user, group and deploy-key entries are instance-local.
func roleLevel(levels []AccessLevel) (int, bool) {
	for _, l := range levels {
		if l.UserID == nil && l.GroupID == nil && l.DeployKeyID == nil {
			return l.AccessLevel, true
		}
	}
	return 0, false
}

// RoleLevels is the role-based part of an allow list, for comparing two rules.
func RoleLevels(levels []AccessLevel) []int {
	var out []int
	for _, l := range levels {
		if l.UserID == nil && l.GroupID == nil && l.DeployKeyID == nil {
			out = append(out, l.AccessLevel)
		}
	}
	return out
}

// Schedules lists pipeline schedules with their variables, which only the
// single-schedule endpoint returns.
func (c *Client) Schedules(ctx context.Context, pid int) ([]Schedule, error) {
	list, err := listAll[Schedule](ctx, c, projectPath(pid, "pipeline_schedules"))
	if err != nil {
		return nil, err
	}
	for i := range list {
		var full Schedule
		if _, err := c.do(ctx, http.MethodGet,
			projectPath(pid, "pipeline_schedules/"+strconv.Itoa(list[i].ID)), nil, &full); err != nil {
			return nil, err
		}
		list[i].Variables = full.Variables
		list[i].Inputs = full.Inputs
	}
	return list, nil
}

// CreateSchedule creates a schedule and its variables. It is created inactive
// unless active is set: its owner is the token's user, not the original owner.
func (c *Client) CreateSchedule(ctx context.Context, pid int, s Schedule, active bool) (int, error) {
	// An interrupted variable copy must not leave an active, incomplete schedule.
	body := map[string]any{
		"description": s.Description,
		"ref":         s.Ref,
		"cron":        s.Cron,
		"active":      false,
	}
	if len(s.Inputs) > 0 {
		body["inputs"] = s.Inputs
	}
	if s.CronTimezone != "" {
		body["cron_timezone"] = s.CronTimezone
	}
	var created Schedule
	if _, err := c.do(ctx, http.MethodPost, projectPath(pid, "pipeline_schedules"), body, &created); err != nil {
		return 0, err
	}
	if created.ID <= 0 {
		return 0, errors.New("GitLab returned no schedule ID")
	}
	return created.ID, c.UpdateSchedule(ctx, pid, s, created, active)
}

// DeployKeys lists the deploy keys enabled on a project.
func (c *Client) DeployKeys(ctx context.Context, pid int) ([]DeployKey, error) {
	return listAll[DeployKey](ctx, c, projectPath(pid, "deploy_keys"))
}

// AddDeployKey adds a deploy key; GitLab links a key it already knows instead of duplicating it.
func (c *Client) AddDeployKey(ctx context.Context, pid int, k DeployKey) error {
	body := map[string]any{"title": k.Title, "key": k.Key, "can_push": k.CanPush}
	if k.ExpiresAt != nil {
		body["expires_at"] = *k.ExpiresAt
	}
	_, err := c.do(ctx, http.MethodPost, projectPath(pid, "deploy_keys"), body, nil)
	return err
}

// Hooks lists project webhooks.
func (c *Client) Hooks(ctx context.Context, pid int) ([]Hook, error) {
	return listAll[Hook](ctx, c, projectPath(pid, "hooks"))
}

// Members lists the project's direct members (not inherited ones).
func (c *Client) Members(ctx context.Context, pid int) ([]Member, error) {
	return listAll[Member](ctx, c, projectPath(pid, "members"))
}

// AddMember adds a user to the project.
func (c *Client) AddMember(ctx context.Context, pid, userID, level int, expiresAt *string) error {
	body := map[string]any{"user_id": userID, "access_level": level}
	if expiresAt != nil {
		body["expires_at"] = *expiresAt
	}
	_, err := c.do(ctx, http.MethodPost, projectPath(pid, "members"), body, nil)
	return err
}

// UpdateMember replaces a direct member's role and expiration, including removing an expiration.
func (c *Client) UpdateMember(ctx context.Context, pid, userID, level int, expiresAt *string) error {
	_, err := c.do(ctx, http.MethodPut, projectPath(pid, "members/"+strconv.Itoa(userID)),
		map[string]any{"access_level": level, "expires_at": expiresAt}, nil)
	return err
}

// UserByUsername finds a user; nil when there is none.
func (c *Client) UserByUsername(ctx context.Context, username string) (*User, error) {
	var users []User
	if _, err := c.do(ctx, http.MethodGet, "users?username="+url.QueryEscape(username), nil, &users); err != nil {
		return nil, err
	}
	for i := range users {
		if users[i].Username == username {
			return &users[i], nil
		}
	}
	return nil, nil
}

// OpenMergeRequests counts the project's open merge requests.
func (c *Client) OpenMergeRequests(ctx context.Context, pid int) (int, error) {
	h, err := c.do(ctx, http.MethodGet, projectPath(pid, "merge_requests?state=opened&per_page=1"), nil, nil)
	if err != nil {
		return 0, err
	}
	n, _ := strconv.Atoi(h.Get("X-Total"))
	return n, nil
}

func projectPath(pid int, rest string) string {
	return "projects/" + strconv.Itoa(pid) + "/" + rest
}

func isNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

// IsNotFound reports whether err is a GitLab 404.
func IsNotFound(err error) bool { return isNotFound(err) }

// SameKey compares two OpenSSH public keys by type and key material, ignoring
// the comment, which GitLab may rewrite.
func SameKey(a, b string) bool {
	fa, fb := strings.Fields(a), strings.Fields(b)
	return len(fa) >= 2 && len(fb) >= 2 && fa[0] == fb[0] && fa[1] == fb[1]
}

// CanCopyProtection reports whether a rule can be copied without instance-local identity mapping.
func CanCopyProtection(b ProtectedBranch) bool {
	for _, levels := range [][]AccessLevel{b.PushAccessLevels, b.MergeAccessLevels, b.UnprotectAccessLevels} {
		if len(levels) > 1 {
			return false
		}
		for _, l := range levels {
			if l.UserID != nil || l.GroupID != nil || l.DeployKeyID != nil {
				return false
			}
		}
	}
	return true
}

// ProtectionLevels returns sorted role levels and identities for comparing complete allow lists.
func ProtectionLevels(levels []AccessLevel) []string {
	out := make([]string, 0, len(levels))
	for _, l := range levels {
		identity := func(id *int) string {
			if id == nil {
				return "-"
			}
			return strconv.Itoa(*id)
		}
		out = append(out, fmt.Sprintf("%d/user:%s/group:%s/key:%s", l.AccessLevel, identity(l.UserID), identity(l.GroupID), identity(l.DeployKeyID)))
	}
	slices.Sort(out)
	return out
}

// ErrProtectionNotApplied means GitLab accepted a protection update without applying its settings.
var ErrProtectionNotApplied = errors.New("GitLab did not apply the requested protection settings; reconcile manually")

// UpdateProtection changes role-based permissions without removing protection.
func (c *Client) UpdateProtection(ctx context.Context, pid int, want, existing ProtectedBranch) error {
	if !CanCopyProtection(want) || !CanCopyProtection(existing) {
		return errors.New("branch protection contains entries requiring manual mapping")
	}
	body := map[string]any{"allow_force_push": want.AllowForcePush, "code_owner_approval_required": want.CodeOwnerApprovalRequired}
	for _, entry := range []struct {
		name           string
		want, existing []AccessLevel
	}{
		{"allowed_to_push", want.PushAccessLevels, existing.PushAccessLevels},
		{"allowed_to_merge", want.MergeAccessLevels, existing.MergeAccessLevels},
		{"allowed_to_unprotect", want.UnprotectAccessLevels, existing.UnprotectAccessLevels},
	} {
		if slices.Equal(ProtectionLevels(entry.want), ProtectionLevels(entry.existing)) {
			continue
		}
		changes := make([]map[string]any, 0, len(entry.want)+len(entry.existing))
		for _, level := range entry.existing {
			if level.ID <= 0 {
				return fmt.Errorf("%s is missing access-level record IDs", entry.name)
			}
			changes = append(changes, map[string]any{"id": level.ID, "_destroy": true})
		}
		for _, level := range entry.want {
			changes = append(changes, map[string]any{"access_level": level.AccessLevel})
		}
		body[entry.name] = changes
	}
	path := projectPath(pid, "protected_branches/"+url.PathEscape(want.Name))
	if _, err := c.do(ctx, http.MethodPatch, path, body, nil); err != nil {
		return err
	}
	var got ProtectedBranch
	if _, err := c.do(ctx, http.MethodGet, path, nil, &got); err != nil {
		return err
	}
	if !slices.Equal(ProtectionLevels(want.PushAccessLevels), ProtectionLevels(got.PushAccessLevels)) ||
		!slices.Equal(ProtectionLevels(want.MergeAccessLevels), ProtectionLevels(got.MergeAccessLevels)) ||
		!slices.Equal(ProtectionLevels(want.UnprotectAccessLevels), ProtectionLevels(got.UnprotectAccessLevels)) ||
		want.AllowForcePush != got.AllowForcePush || want.CodeOwnerApprovalRequired != got.CodeOwnerApprovalRequired {
		return ErrProtectionNotApplied
	}
	return nil
}
