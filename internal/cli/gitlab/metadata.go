package gitlabcli

import (
	"context"
	"fmt"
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
	for _, v := range src {
		existing, exists := have[varName(v)]
		if err := m.syncVariable(ctx, v, existing, exists); err != nil {
			return fmt.Errorf("variable %s: %w", varName(v), err)
		}
	}
	return nil
}

func (m *migration) syncVariable(ctx context.Context, v, existing gitlab.Variable, exists bool) error {
	name := varName(v)
	switch {
	case v.Value == nil && exists:
		m.row("variable", name, "kept", "hidden on the source; the destination value is left as is")
	case v.Value == nil:
		m.row("variable", name, "not copied", "hidden: GitLab never returns its value; set it on the destination by hand")
	case exists && existing.Value == nil:
		m.row("variable", name, "kept", "hidden on the destination; its value cannot be compared")
	case exists && sameVariable(v, existing):
		m.row("variable", name, "up to date", "")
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
	return slices.Equal(gitlab.RoleLevels(a.PushAccessLevels), gitlab.RoleLevels(b.PushAccessLevels)) &&
		slices.Equal(gitlab.RoleLevels(a.MergeAccessLevels), gitlab.RoleLevels(b.MergeAccessLevels)) &&
		a.AllowForcePush == b.AllowForcePush
}

func levelsDetail(b gitlab.ProtectedBranch) string {
	return fmt.Sprintf("push %v, merge %v", gitlab.RoleLevels(b.PushAccessLevels), gitlab.RoleLevels(b.MergeAccessLevels))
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
	for _, b := range src {
		existing, exists := have[b.Name]
		if err := m.protectBranch(ctx, b, existing, exists); err != nil {
			return fmt.Errorf("protected branch %s: %w", b.Name, err)
		}
	}
	return nil
}

func (m *migration) protectBranch(ctx context.Context, b, existing gitlab.ProtectedBranch, exists bool) error {
	switch {
	case exists && sameProtection(b, existing):
		m.row("protected branch", b.Name, "up to date", levelsDetail(b))
	case exists && !m.fresh:
		m.row("protected branch", b.Name, "kept",
			"the destination rule differs ("+levelsDetail(existing)+"; source "+levelsDetail(b)+")")
	case exists:
		if !m.opts.dryRun {
			if err := m.env.dst.UnprotectBranch(ctx, m.dstID(), b.Name); err != nil {
				return err
			}
			if err := m.env.dst.ProtectBranch(ctx, m.dstID(), b); err != nil {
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

func (m *migration) protectedTags(ctx context.Context) error {
	src, err := m.env.src.ProtectedTags(ctx, m.srcProj.ID)
	if err != nil {
		return fmt.Errorf("source protected tags: %w", err)
	}
	have := map[string]bool{}
	if m.dstProj != nil {
		dst, err := m.env.dst.ProtectedTags(ctx, m.dstID())
		if err != nil {
			return fmt.Errorf("destination protected tags: %w", err)
		}
		for _, t := range dst {
			have[t.Name] = true
		}
	}
	for _, t := range src {
		if have[t.Name] {
			m.row("protected tag", t.Name, "kept", "already protected on the destination")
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
	have := map[string]bool{}
	if m.dstProj != nil {
		dst, err := m.env.dst.Schedules(ctx, m.dstID())
		if err != nil {
			return fmt.Errorf("destination pipeline schedules: %w", err)
		}
		for _, s := range dst {
			have[scheduleKey(s)] = true
		}
	}
	for _, s := range src {
		name := s.Description + " (" + s.Cron + ")"
		if have[scheduleKey(s)] {
			m.row("schedule", name, "up to date", "")
			continue
		}
		active := s.Active && m.opts.activateSchedules
		if !m.opts.dryRun {
			if err := m.env.dst.CreateSchedule(ctx, m.dstID(), s, active); err != nil {
				return fmt.Errorf("pipeline schedule %q: %w", s.Description, err)
			}
		}
		state := "inactive"
		if active {
			state = "active"
		}
		m.row("schedule", name, m.act("create"), fmt.Sprintf("%s, %d variable(s); owner is the destination token's user", state, len(s.Variables)))
	}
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
		if slices.ContainsFunc(dst, func(d gitlab.DeployKey) bool { return gitlab.SameKey(d.Key, k.Key) }) {
			m.row("deploy key", k.Title, "up to date", "")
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

// members adds source members that exist on the destination; users come from LDAP, so a failure is only reported.
func (m *migration) members(ctx context.Context) error {
	src, err := m.env.src.Members(ctx, m.srcProj.ID)
	if err != nil {
		return fmt.Errorf("source members: %w", err)
	}
	have := map[string]bool{}
	if m.dstProj != nil {
		dst, err := m.env.dst.Members(ctx, m.dstID())
		if err != nil {
			return fmt.Errorf("destination members: %w", err)
		}
		for _, mem := range dst {
			have[mem.Username] = true
		}
	}
	for _, mem := range src {
		if have[mem.Username] {
			m.row("member", mem.Username, "up to date", "")
			continue
		}
		u, err := m.env.dst.UserByUsername(ctx, mem.Username)
		switch {
		case err != nil:
			m.row("member", mem.Username, "not copied", err.Error())
			continue
		case u == nil:
			m.row("member", mem.Username, "not copied", "no such user on the destination")
			continue
		case u.State != "active":
			m.row("member", mem.Username, "not copied", "user is "+u.State+" on the destination")
			continue
		}
		if !m.opts.dryRun {
			if err := m.env.dst.AddMember(ctx, m.dstID(), u.ID, mem.AccessLevel, mem.ExpiresAt); err != nil {
				m.row("member", mem.Username, "not copied", err.Error())
				continue
			}
		}
		m.row("member", mem.Username, m.act("add"), fmt.Sprintf("access level %d", mem.AccessLevel))
	}
	return nil
}
