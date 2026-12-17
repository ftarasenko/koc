package gitlabcli

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"

	"github.com/ftarasenko/koc/internal/gitlab"
)

// planMetadata carries settings over, or in a dry run reports what it would
// carry. A project that does not exist yet has none of them.
func (m *migration) planMetadata(ctx context.Context) error {
	steps := []func(context.Context) error{
		m.variables, m.protectedBranches, m.protectedTags, m.schedules, m.deployKeys, m.members,
	}
	for _, step := range steps {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (m *migration) dstID() int {
	if m.dstProj == nil {
		return 0
	}
	return m.dstProj.ID
}

func varName(v gitlab.Variable) string {
	if v.EnvironmentScope == "" || v.EnvironmentScope == "*" {
		return v.Key
	}
	return v.Key + " [" + v.EnvironmentScope + "]"
}

func sameVariable(a, b gitlab.Variable) bool {
	return a.Value != nil && b.Value != nil && *a.Value == *b.Value &&
		a.VariableType == b.VariableType && a.Protected == b.Protected &&
		a.Masked == b.Masked && a.Raw == b.Raw && a.Hidden == b.Hidden &&
		deref(a.Description) == deref(b.Description)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (m *migration) variables(ctx context.Context) error {
	src, err := m.env.src.Variables(ctx, m.srcProj.ID)
	if err != nil {
		return fmt.Errorf("source variables: %w", err)
	}
	have := map[string]gitlab.Variable{}
	if m.dstProj != nil {
		dst, err := m.env.dst.Variables(ctx, m.dstID())
		if err != nil {
			return fmt.Errorf("destination variables: %w", err)
		}
		for _, v := range dst {
			have[varName(v)] = v
		}
	}
	if err := m.inheritedVariables(ctx, src, have); err != nil {
		return err
	}
	for _, v := range src {
		existing, exists := have[varName(v)]
		if err := m.syncVariable(ctx, v, existing, exists); err != nil {
			return fmt.Errorf("variable %s: %w", varName(v), err)
		}
	}
	return nil
}

func (m *migration) inheritedVariables(ctx context.Context, src []gitlab.Variable, have map[string]gitlab.Variable) error {
	inherited, missing, err := m.env.src.InheritedKeys(ctx, m.opts.namespace)
	if err != nil {
		return fmt.Errorf("source inherited variables: %w", err)
	}
	for _, path := range missing {
		m.gap("inherited variables", path, "cannot inspect source variable keys")
	}
	if len(inherited) == 0 {
		return nil
	}
	dest, missing, err := m.env.dst.InheritedKeys(ctx, m.opts.dstNamespace)
	if err != nil {
		return fmt.Errorf("destination inherited variables: %w", err)
	}
	for _, path := range missing {
		m.gap("inherited variables", path, "cannot inspect destination variable keys")
	}
	visible := map[string]bool{}
	for name := range have {
		visible[name] = true
	}
	for _, v := range src {
		visible[varName(v)] = true
	}
	for _, v := range dest {
		visible[varName(gitlab.Variable{Key: v.Key, EnvironmentScope: v.EnvironmentScope})] = true
	}
	gaps := map[string]bool{}
	for _, v := range inherited {
		name := varName(gitlab.Variable{Key: v.Key, EnvironmentScope: v.EnvironmentScope})
		if !visible[name] {
			gaps[name] = true
		}
	}
	for _, name := range sortedKeys(gaps) {
		detail := "missing on destination"
		if len(missing) > 0 {
			detail = "cannot confirm visibility on destination"
		}
		m.gap("inherited variable", name, detail)
	}
	return nil
}

func (m *migration) syncVariable(ctx context.Context, v, existing gitlab.Variable, exists bool) error {
	name := varName(v)
	switch {
	case v.Value == nil && exists:
		m.gap("variable", name, "source value is unreadable; destination left unchanged")
	case v.Value == nil:
		m.gap("variable", name, "source value is unreadable; set and verify it manually")
	case exists && existing.Value == nil:
		m.gap("variable", name, "destination value is unreadable; it cannot be verified")
	case exists && sameVariable(v, existing):
		m.row("variable", name, "up to date", "")
	case exists && (m.opts.verify || !m.opts.overwriteVariables):
		m.gap("variable", name, "destination differs; pass --overwrite-variables to replace it")
	case exists:
		if !m.opts.dryRun {
			if err := m.env.dst.UpdateVariable(ctx, m.dstID(), v, *v.Value); err != nil {
				return err
			}
		}
		m.row("variable", name, m.act("update"), "")
	default:
		if !m.opts.dryRun {
			if err := m.env.dst.CreateVariable(ctx, m.dstID(), v, *v.Value); err != nil {
				return err
			}
		}
		m.row("variable", name, m.act("create"), v.VariableType)
	}
	return nil
}

func sameProtection(a, b gitlab.ProtectedBranch) bool {
	return slices.Equal(gitlab.ProtectionLevels(a.PushAccessLevels), gitlab.ProtectionLevels(b.PushAccessLevels)) &&
		slices.Equal(gitlab.ProtectionLevels(a.MergeAccessLevels), gitlab.ProtectionLevels(b.MergeAccessLevels)) &&
		slices.Equal(gitlab.ProtectionLevels(a.UnprotectAccessLevels), gitlab.ProtectionLevels(b.UnprotectAccessLevels)) &&
		a.AllowForcePush == b.AllowForcePush && a.CodeOwnerApprovalRequired == b.CodeOwnerApprovalRequired
}

func levelsDetail(b gitlab.ProtectedBranch) string {
	return fmt.Sprintf("push %v, merge %v, unprotect %v, force %t, code owners %t", gitlab.ProtectionLevels(b.PushAccessLevels), gitlab.ProtectionLevels(b.MergeAccessLevels), gitlab.ProtectionLevels(b.UnprotectAccessLevels), b.AllowForcePush, b.CodeOwnerApprovalRequired)
}

// protectedBranches copies branch rules; on a fresh project the rule GitLab adds on the first push yields to the source's.
func (m *migration) protectedBranches(ctx context.Context) error {
	src, err := m.env.src.ProtectedBranches(ctx, m.srcProj.ID)
	if err != nil {
		return fmt.Errorf("source protected branches: %w", err)
	}
	have := map[string]gitlab.ProtectedBranch{}
	if m.dstProj != nil {
		dst, err := m.env.dst.ProtectedBranches(ctx, m.dstID())
		if err != nil {
			return fmt.Errorf("destination protected branches: %w", err)
		}
		for _, b := range dst {
			have[b.Name] = b
		}
	}
	inSource := map[string]bool{}
	for _, b := range src {
		inSource[b.Name] = true
		existing, exists := have[b.Name]
		if err := m.protectBranch(ctx, b, existing, exists); err != nil {
			return fmt.Errorf("protected branch %s: %w", b.Name, err)
		}
	}
	if auto, ok := have[m.srcProj.DefaultBranch]; ok && m.fresh && !m.priorProtections[auto.Name] && !inSource[auto.Name] {
		if !m.opts.dryRun {
			if err := m.env.dst.UnprotectBranch(ctx, m.dstID(), auto.Name); err != nil {
				return fmt.Errorf("protected branch %s: %w", auto.Name, err)
			}
		}
		m.row("protected branch", auto.Name, m.act("remove"), levelsDetail(auto)+" (the instance default; the source has no such rule)")
	}
	return nil
}

func (m *migration) protectBranch(ctx context.Context, b, existing gitlab.ProtectedBranch, exists bool) error {
	if !gitlab.CanCopyProtection(b) || (exists && !gitlab.CanCopyProtection(existing)) {
		m.gap("protected branch", b.Name, "user, group, deploy-key or multiple role entries require manual mapping; destination rule left unchanged")
		return nil
	}
	switch {
	case exists && sameProtection(b, existing):
		m.row("protected branch", b.Name, "up to date", levelsDetail(b))
	case exists && (!m.fresh || m.priorProtections[b.Name]):
		detail := "the destination rule differs (" + levelsDetail(existing) + "; source " + levelsDetail(b) + ")"
		if m.opts.verify {
			m.gap("protected branch", b.Name, detail)
		} else {
			m.row("protected branch", b.Name, "kept", detail)
		}
	case exists:
		if !m.opts.dryRun {
			if err := m.replaceProtection(ctx, b, existing); err != nil {
				if errors.Is(err, gitlab.ErrProtectionNotApplied) {
					m.gap("protected branch", b.Name, err.Error())
					return nil
				}
				return err
			}
		}
		m.row("protected branch", b.Name, m.act("replace"), levelsDetail(b)+" (was the instance default)")
	default:
		if !m.opts.dryRun {
			if err := m.env.dst.ProtectBranch(ctx, m.dstID(), b); err != nil {
				return err
			}
		}
		m.row("protected branch", b.Name, m.act("create"), levelsDetail(b))
	}
	return nil
}

func (m *migration) replaceProtection(ctx context.Context, b, existing gitlab.ProtectedBranch) error {
	return m.env.dst.UpdateProtection(ctx, m.dstID(), b, existing)
}

func (m *migration) protectedTags(ctx context.Context) error {
	src, err := m.env.src.ProtectedTags(ctx, m.srcProj.ID)
	if err != nil {
		return fmt.Errorf("source protected tags: %w", err)
	}
	have := map[string]gitlab.ProtectedTag{}
	if m.dstProj != nil {
		dst, err := m.env.dst.ProtectedTags(ctx, m.dstID())
		if err != nil {
			return fmt.Errorf("destination protected tags: %w", err)
		}
		for _, t := range dst {
			have[t.Name] = t
		}
	}
	for _, t := range src {
		existing, exists := have[t.Name]
		if !gitlab.CanCopyProtection(gitlab.ProtectedBranch{PushAccessLevels: t.CreateAccessLevels}) || (exists && !gitlab.CanCopyProtection(gitlab.ProtectedBranch{PushAccessLevels: existing.CreateAccessLevels})) {
			m.gap("protected tag", t.Name, "allow list requires manual identity mapping; destination rule left unchanged")
			continue
		}
		if exists {
			if slices.Equal(gitlab.ProtectionLevels(t.CreateAccessLevels), gitlab.ProtectionLevels(existing.CreateAccessLevels)) {
				m.row("protected tag", t.Name, "up to date", "")
			} else {
				m.gap("protected tag", t.Name, "destination create allow list differs; reconcile manually")
			}
			continue
		}
		if !m.opts.dryRun {
			if err := m.env.dst.ProtectTag(ctx, m.dstID(), t); err != nil {
				return fmt.Errorf("protected tag %s: %w", t.Name, err)
			}
		}
		m.row("protected tag", t.Name, m.act("create"), fmt.Sprintf("create %v", gitlab.RoleLevels(t.CreateAccessLevels)))
	}
	return nil
}

func scheduleKey(s gitlab.Schedule) string { return s.Description + "\x00" + s.Ref + "\x00" + s.Cron }

func (m *migration) schedules(ctx context.Context) error {
	src, err := m.env.src.Schedules(ctx, m.srcProj.ID)
	if err != nil {
		return fmt.Errorf("source pipeline schedules: %w", err)
	}
	have := map[string][]gitlab.Schedule{}
	if m.dstProj != nil {
		dst, err := m.env.dst.Schedules(ctx, m.dstID())
		if err != nil {
			return fmt.Errorf("destination pipeline schedules: %w", err)
		}
		for _, s := range dst {
			have[scheduleKey(s)] = append(have[scheduleKey(s)], s)
		}
	}
	return m.matchSchedules(ctx, src, have)
}

func (m *migration) matchSchedules(ctx context.Context, src []gitlab.Schedule, have map[string][]gitlab.Schedule) error {
	matched := m.closestSchedules(src, have)
	pending := map[string][]gitlab.Schedule{}
	for i, s := range src {
		k := scheduleKey(s)
		d, ok := matched[i]
		if !ok {
			pending[k] = append(pending[k], s)
			continue
		}
		m.row("schedule", s.Description+" ("+s.Cron+")", "up to date", "")
		m.mapIDs(len(m.rows)-1, s.ID, d.ID)
	}
	for _, k := range sortedKeys(pending) {
		group, matches := pending[k], have[k]
		for _, s := range group {
			if len(matches) > 0 && (len(group) > 1 || len(matches) > 1) {
				m.gap("schedule", s.Description, "ambiguous destination schedules")
				m.mapIDs(len(m.rows)-1, s.ID, 0)
				continue
			}
			var d gitlab.Schedule
			if len(matches) == 1 {
				d = matches[0]
			}
			if err := m.syncSchedule(ctx, s, d, len(matches) == 1); err != nil {
				return err
			}
		}
	}
	return nil
}

// closestSchedules pairs source schedules, by index, with destination ones. It
// pairs as many as it can, so a schedule that fits only one destination is not
// left out by another that fits several; among equal pairings a source takes the
// destination with the fewest extra variables. The paired ones leave have.
func (m *migration) closestSchedules(src []gitlab.Schedule, have map[string][]gitlab.Schedule) map[int]gitlab.Schedule {
	byKey := map[string][]int{}
	for i, s := range src {
		byKey[scheduleKey(s)] = append(byKey[scheduleKey(s)], i)
	}
	matched := map[int]gitlab.Schedule{}
	for k, group := range byKey {
		dst := have[k]
		order := slices.Clone(group)
		slices.SortStableFunc(order, func(a, b int) int { return len(src[b].Variables) - len(src[a].Variables) })
		fits := map[int][]int{}
		for _, i := range order {
			for j, d := range dst {
				if gitlab.SameSchedule(src[i], d, m.wantActive(src[i], d)) {
					fits[i] = append(fits[i], j)
				}
			}
			slices.SortStableFunc(fits[i], func(a, b int) int { return len(dst[a].Variables) - len(dst[b].Variables) })
		}
		owner := map[int]int{} // destination index -> source index
		for _, i := range order {
			augment(i, fits, owner, map[int]bool{})
		}
		var left []gitlab.Schedule
		for j, d := range dst {
			if i, ok := owner[j]; ok {
				matched[i] = d
			} else {
				left = append(left, d)
			}
		}
		have[k] = left
	}
	return matched
}

func (m *migration) wantActive(s, d gitlab.Schedule) bool {
	if m.opts.activateSchedules {
		return s.Active
	}
	return d.Active
}

// augment finds a destination for source i, moving an earlier pairing when that
// frees one (the augmenting path of a bipartite matching).
func augment(i int, fits map[int][]int, owner map[int]int, seen map[int]bool) bool {
	for _, j := range fits[i] {
		if seen[j] {
			continue
		}
		seen[j] = true
		if prev, ok := owner[j]; !ok || augment(prev, fits, owner, seen) {
			owner[j] = i
			return true
		}
	}
	return false
}

func (m *migration) syncSchedule(ctx context.Context, s, existing gitlab.Schedule, exists bool) error {
	name := s.Description + " (" + s.Cron + ")"
	active := s.Active && m.opts.activateSchedules
	if exists && !m.opts.activateSchedules {
		active = existing.Active
	}
	verb := "create"
	if exists {
		verb = "update"
	}
	if !m.opts.dryRun {
		var err error
		if exists {
			err = m.env.dst.UpdateSchedule(ctx, m.dstID(), s, existing, active)
		} else {
			existing.ID, err = m.env.dst.CreateSchedule(ctx, m.dstID(), s, active)
		}
		if err != nil {
			m.row("schedule", name, "failed", "schedule synchronization incomplete")
			m.mapIDs(len(m.rows)-1, s.ID, existing.ID)
			return fmt.Errorf("pipeline schedule %q: %w", s.Description, err)
		}
	}
	state := "inactive"
	if active {
		state = "active"
	}
	detail := fmt.Sprintf("%s, %d variable(s)", state, len(s.Variables))
	if !exists {
		detail += "; owner is the destination token's user"
	}
	m.row("schedule", name, m.act(verb), detail)
	m.mapIDs(len(m.rows)-1, s.ID, existing.ID)
	return nil
}

func (m *migration) deployKeys(ctx context.Context) error {
	src, err := m.env.src.DeployKeys(ctx, m.srcProj.ID)
	if err != nil {
		return fmt.Errorf("source deploy keys: %w", err)
	}
	var dst []gitlab.DeployKey
	if m.dstProj != nil {
		if dst, err = m.env.dst.DeployKeys(ctx, m.dstID()); err != nil {
			return fmt.Errorf("destination deploy keys: %w", err)
		}
	}
	for _, k := range src {
		if i := slices.IndexFunc(dst, func(d gitlab.DeployKey) bool { return gitlab.SameKey(d.Key, k.Key) }); i >= 0 {
			if dst[i].CanPush != k.CanPush || deref(dst[i].ExpiresAt) != deref(k.ExpiresAt) {
				m.gap("deploy key", k.Title, "push permission or expiration differs; reconcile manually")
			} else {
				m.row("deploy key", k.Title, "up to date", "")
			}
			continue
		}
		if !m.opts.dryRun {
			if err := m.env.dst.AddDeployKey(ctx, m.dstID(), k); err != nil {
				return fmt.Errorf("deploy key %s: %w", k.Title, err)
			}
		}
		m.row("deploy key", k.Title, m.act("add"), fmt.Sprintf("can_push=%t", k.CanPush))
	}
	return nil
}

// botUser matches the users GitLab creates for project and group access tokens.
var botUser = regexp.MustCompile(`^(project|group)_\d+_bot`)

// members synchronizes direct memberships for users available on the destination.
func (m *migration) members(ctx context.Context) error {
	src, err := m.env.src.Members(ctx, m.srcProj.ID)
	if err != nil {
		return fmt.Errorf("source members: %w", err)
	}
	have := map[string]gitlab.Member{}
	if m.dstProj != nil {
		dst, err := m.env.dst.Members(ctx, m.dstID())
		if err != nil {
			return fmt.Errorf("destination members: %w", err)
		}
		for _, mem := range dst {
			have[mem.Username] = mem
		}
	}
	for _, mem := range src {
		if existing, exists := have[mem.Username]; exists {
			if err := m.syncMember(ctx, mem, existing); err != nil {
				return err
			}
			continue
		}
		if err := m.addMember(ctx, mem); err != nil {
			return err
		}
	}
	return nil
}

// addMember adds a source member the destination project lacks.
func (m *migration) addMember(ctx context.Context, mem gitlab.Member) error {
	switch {
	case mem.State != "" && mem.State != "active":
		m.row("member", mem.Username, "not copied", "user is "+mem.State+" on the source")
		return nil
	case botUser.MatchString(mem.Username):
		m.row("member", mem.Username, "not copied", "bot of a source access token; access tokens are not moved")
		return nil
	}
	u, err := m.env.dst.UserByUsername(ctx, mem.Username)
	switch {
	case err != nil && ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		return fmt.Errorf("member %s lookup: %w", mem.Username, err)
	case u == nil:
		m.gap("member", mem.Username, "no such user on the destination")
		return nil
	case u.State != "active":
		m.gap("member", mem.Username, "user is "+u.State+" on the destination")
		return nil
	}
	if !m.opts.dryRun {
		if err := m.env.dst.AddMember(ctx, m.dstID(), u.ID, mem.AccessLevel, mem.ExpiresAt); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("member %s: %w", mem.Username, err)
		}
	}
	m.row("member", mem.Username, m.act("add"), fmt.Sprintf("access level %d", mem.AccessLevel))
	return nil
}

func (m *migration) syncMember(ctx context.Context, src, dst gitlab.Member) error {
	if src.State != "" && src.State != "active" || botUser.MatchString(src.Username) {
		m.row("member", src.Username, "not copied", "source user is inactive or an access-token bot")
		return nil
	}
	if dst.State != "active" {
		m.gap("member", src.Username, "user is "+dst.State+" on the destination")
		return nil
	}
	if dst.AccessLevel == src.AccessLevel && deref(dst.ExpiresAt) == deref(src.ExpiresAt) {
		m.row("member", src.Username, "up to date", "")
		return nil
	}
	if m.opts.verify || !m.opts.overwriteMembers {
		m.gap("member", src.Username, "destination role or expiration differs; pass --overwrite-members to replace it")
		return nil
	}
	if !m.opts.dryRun {
		if err := m.env.dst.UpdateMember(ctx, m.dstID(), dst.ID, src.AccessLevel, src.ExpiresAt); err != nil {
			return fmt.Errorf("member %s: %w", src.Username, err)
		}
	}
	m.row("member", src.Username, m.act("update"), fmt.Sprintf("access level %d", src.AccessLevel))
	return nil
}

func (m *migration) verifyProjectSettings() {
	if m.srcProj == nil || m.dstProj == nil {
		return
	}
	for _, name := range projectSettings {
		want, ok := m.srcProj.Attrs[name]
		if !ok || want == nil {
			continue
		}
		have := m.dstProj.Attrs[name]
		if name == "topics" {
			want = sortedTopics(want)
			have = sortedTopics(have)
		}
		if !reflect.DeepEqual(want, have) {
			m.gap("project setting", name, "destination differs from source")
		}
	}
}

func sortedTopics(value any) []string {
	var topics []string
	switch values := value.(type) {
	case []string:
		topics = append(topics, values...)
	case []any:
		for _, v := range values {
			if topic, ok := v.(string); ok {
				topics = append(topics, topic)
			}
		}
	}
	slices.Sort(topics)
	return topics
}
