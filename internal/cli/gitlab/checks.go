package gitlabcli

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"

	"gopkg.in/yaml.v3"
)

// checkContent warns, without changing anything, about the source domain in the repository
// or its variables and about CI includes the destination cannot resolve.
func (m *migration) checkContent(ctx context.Context) {
	rev := m.srcProj.DefaultBranch
	if rev == "" {
		return
	}
	if domain := sourceDomain(m.env.src.URL()); domain != "" {
		m.checkDomain(ctx, rev, domain)
	}
	m.checkIncludes(ctx, rev)
}

// sourceDomain is the source host minus its first label, the domain an installation's services share;
// an IP or a host of fewer than three labels is kept whole.
func sourceDomain(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if net.ParseIP(host) != nil {
		return host
	}
	if labels := strings.Split(host, "."); len(labels) >= 3 {
		return strings.Join(labels[1:], ".")
	}
	return host
}

func (m *migration) checkDomain(ctx context.Context, rev, domain string) {
	files, err := m.env.git.GrepFiles(ctx, m.mirror, rev, domain)
	if err != nil {
		m.row("check", domain, "unchecked", err.Error())
		return
	}
	var vars []string
	list, err := m.env.src.Variables(ctx, m.srcProj.ID)
	if err != nil {
		m.row("check", domain, "unchecked", "variables: "+err.Error())
	}
	for _, v := range list {
		if v.Value != nil && strings.Contains(*v.Value, domain) {
			vars = append(vars, v.Key)
		}
	}
	if len(files) == 0 && len(vars) == 0 {
		return
	}
	var where []string
	if len(files) > 0 {
		where = append(where, fmt.Sprintf("%d file(s) on %s: %s", len(files), rev, strings.Join(files, ", ")))
	}
	if len(vars) > 0 {
		where = append(where, "variables: "+strings.Join(vars, ", "))
	}
	m.row("check", domain, "warning", "the source domain is referenced in "+strings.Join(where, "; ")+"; not rewritten")
}

// ciInclude is one entry of a .gitlab-ci.yml "include".
type ciInclude struct {
	Project string `yaml:"project"`
	Ref     string `yaml:"ref"`
}

// ciIncludes extracts the project includes; "include" may be one entry or a
// list, and an entry may be a plain string (a local file).
func ciIncludes(doc []byte) ([]ciInclude, error) {
	var top struct {
		Include yaml.Node `yaml:"include"`
	}
	if err := yaml.Unmarshal(doc, &top); err != nil {
		return nil, err
	}
	var nodes []*yaml.Node
	switch top.Include.Kind {
	case yaml.SequenceNode:
		nodes = top.Include.Content
	case yaml.MappingNode:
		nodes = []*yaml.Node{&top.Include}
	}
	var out []ciInclude
	for _, n := range nodes {
		if n.Kind == yaml.AliasNode {
			n = n.Alias
		}
		if n.Kind != yaml.MappingNode {
			continue
		}
		var inc ciInclude
		if err := n.Decode(&inc); err != nil {
			return nil, err
		}
		if inc.Project != "" {
			out = append(out, inc)
		}
	}
	return out, nil
}

func (m *migration) checkIncludes(ctx context.Context, rev string) {
	doc, ok, err := m.env.git.Show(ctx, m.mirror, rev, ".gitlab-ci.yml")
	if err != nil {
		m.row("check", ".gitlab-ci.yml", "unchecked", err.Error())
		return
	}
	if !ok {
		return
	}
	incs, err := ciIncludes(doc)
	if err != nil {
		m.row("check", ".gitlab-ci.yml", "unchecked", "not valid YAML: "+err.Error())
		return
	}
	for _, inc := range incs {
		if strings.Contains(inc.Ref, "$") || strings.Contains(inc.Project, "$") {
			continue
		}
		name := inc.Project + "@" + inc.Ref
		found, err := m.env.dst.IncludeExists(ctx, inc.Project, inc.Ref)
		switch {
		case err != nil:
			m.row("check", name, "unchecked", err.Error())
		case !found:
			m.row("check", name, "warning",
				"CI include: the destination has no such project or ref; pipelines fail until the include is updated")
		}
	}
}
