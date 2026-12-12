package gitlabcli

import (
	"context"
	"fmt"
	"strings"

	"github.com/ftarasenko/koc/internal/gitlab"
)

func (m *migration) acceptDestination(p *gitlab.Project, path string) error {
	if !strings.EqualFold(p.PathWithNamespace, path) {
		return fmt.Errorf("destination %s resolved to %s; refusing migration", path, p.PathWithNamespace)
	}
	m.dstProj = p
	return m.checkVisibility()
}

func (m *migration) checkVisibility() error {
	if m.dstProj == nil {
		return nil
	}
	levels := map[string]int{"private": 0, "internal": 1, "public": 2}
	src, _ := m.srcProj.Attrs["visibility"].(string)
	dst, _ := m.dstProj.Attrs["visibility"].(string)
	from, srcKnown := levels[src]
	to, dstKnown := levels[dst]
	if !srcKnown || !dstKnown {
		return fmt.Errorf("cannot establish source and destination visibility")
	}
	access := func(p *gitlab.Project, visibility int) int {
		switch p.Attrs["repository_access_level"] {
		case "disabled":
			return -1
		case "private":
			return 0
		case "enabled":
			return visibility
		default:
			return -2
		}
	}
	source, target := access(m.srcProj, from), access(m.dstProj, to)
	if source == -2 || target == -2 {
		return fmt.Errorf("cannot establish repository access levels")
	}
	if to <= from && target > source {
		if m.opts.verify {
			m.gap("project", m.dstProj.PathWithNamespace, "destination repository access is broader than source")
			return nil
		}
		return fmt.Errorf("destination repository access is broader than source")
	}
	if to <= from {
		return nil
	}
	if m.opts.verify {
		m.gap("project", m.dstProj.PathWithNamespace, "destination visibility is broader than source ("+dst+" vs "+src+")")
		return nil
	}
	return fmt.Errorf("destination visibility %s is broader than source %s; narrow the destination visibility before migrating", dst, src)
}

func (m *migration) snapshotProtections(ctx context.Context) error {
	if m.dstProj == nil {
		return nil
	}
	rules, err := m.env.dst.ProtectedBranches(ctx, m.dstID())
	if err != nil {
		return fmt.Errorf("snapshotting destination protections: %w", err)
	}
	m.priorProtections = make(map[string]bool, len(rules))
	for _, rule := range rules {
		m.priorProtections[rule.Name] = true
	}
	return nil
}

func (m *migration) checkMergeRequests(ctx context.Context, updates []gitlab.RefUpdate) error {
	if m.dstProj == nil {
		return nil
	}
	for _, update := range updates {
		branch, ok := strings.CutPrefix(update.Ref, "refs/heads/")
		if !ok {
			continue
		}
		open, err := m.env.dst.BranchHasOpenMergeRequest(ctx, m.dstID(), branch)
		if err != nil {
			return fmt.Errorf("checking destination merge requests: %w", err)
		}
		if open {
			m.row("branch", branch, "conflict", "an open merge request can trigger a pipeline despite ci.skip")
			if !m.opts.verify {
				return fmt.Errorf("branch %s has an open merge request; refusing a push that could run its pipeline; nothing was written", branch)
			}
		}
	}
	return nil
}
