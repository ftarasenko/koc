package gitlabtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/ftarasenko/koc/internal/gitlab"
)

// Settle gives a project seeded through Commit its default branch and the
// default-branch protection, as a first push would.
func (s *Server) Settle(p *Project) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settleDefault(p)
}

func (s *Server) count(r *http.Request, pattern string) { s.Requests[r.Method+" "+pattern]++ }

// api routes one /api/v4 request; rest is the escaped path after the prefix.
func (s *Server) api(w http.ResponseWriter, r *http.Request, rest string) {
	seg := strings.Split(rest, "/")
	switch {
	case rest == "admin/ci/variables" && r.Method == http.MethodGet:
		page(w, r, s.InstanceVariables)
	case len(seg) == 3 && seg[0] == "groups" && seg[2] == "variables" && r.Method == http.MethodGet:
		page(w, r, s.GroupVariables[unescape(seg[1])])
	case rest == "version":
		writeJSON(w, http.StatusOK, map[string]any{"version": s.Version, "revision": "fake"})
	case rest == "users" && r.Method == http.MethodGet:
		var out []gitlab.User
		if u := s.users[r.URL.Query().Get("username")]; u != nil {
			out = append(out, *u)
		}
		page(w, r, out)
	case len(seg) == 2 && seg[0] == "namespaces":
		ns := s.ns[unescape(seg[1])]
		if ns == nil {
			notFound(w, "Namespace")
			return
		}
		writeJSON(w, http.StatusOK, ns)
	case rest == "projects" && r.Method == http.MethodPost:
		s.count(r, "projects")
		s.postProject(w, r)
	case len(seg) >= 2 && seg[0] == "projects":
		p := s.lookup(unescape(seg[1]))
		if p == nil {
			notFound(w, "Project")
			return
		}
		s.projectAPI(w, r, p, seg[2:])
	default:
		notFound(w, "")
	}
}

func (s *Server) lookup(ref string) *Project {
	if id, err := strconv.Atoi(ref); err == nil {
		return s.projects[id]
	}
	return s.byPath(ref)
}

func (s *Server) projectJSON(p *Project) map[string]any {
	out := map[string]any{}
	for k, v := range p.Attrs {
		out[k] = v
	}
	out["id"] = p.ID
	out["name"] = p.Name
	out["path"] = p.Path
	out["path_with_namespace"] = p.FullPath()
	out["http_url_to_repo"] = s.URL + "/" + p.FullPath() + ".git"
	if p.DefaultBranch != "" {
		out["default_branch"] = p.DefaultBranch
	} else {
		out["default_branch"] = nil
	}
	return out
}

func (s *Server) postProject(w http.ResponseWriter, r *http.Request) {
	body := decode(r)
	var ns string
	for path, n := range s.ns {
		if n.ID == num(body, "namespace_id") {
			ns = path
		}
	}
	if ns == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": map[string]any{"namespace": []string{"is not valid"}}})
		return
	}
	path := str(body, "path")
	if s.byPath(ns+"/"+path) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": map[string]any{"path": []string{"has already been taken"}}})
		return
	}
	attrs := map[string]any{}
	for k, v := range body {
		switch k {
		case "name", "path", "namespace_id", "initialize_with_readme":
		default:
			attrs[k] = v
		}
	}
	p, err := s.createProject(ns, str(body, "name"), path, attrs) //nolint:contextcheck // the fake runs git to completion whatever the request does
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, s.projectJSON(p))
}

func (s *Server) projectAPI(w http.ResponseWriter, r *http.Request, p *Project, seg []string) {
	sub := strings.Join(seg, "/")
	switch {
	case sub == "" && r.Method == http.MethodDelete:
		delete(s.projects, p.ID)
		w.WriteHeader(http.StatusAccepted)
	case sub == "" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, s.projectJSON(p))
	case sub == "" && r.Method == http.MethodPut:
		s.count(r, "project")
		body := decode(r)
		if b := str(body, "default_branch"); b != "" {
			p.DefaultBranch = b
		}
		writeJSON(w, http.StatusOK, s.projectJSON(p))
	case len(seg) == 3 && seg[0] == "repository":
		s.repositoryAPI(w, p, seg)
	case seg[0] == "variables":
		s.variablesAPI(w, r, p, seg)
	case seg[0] == "protected_branches":
		s.protectedAPI(w, r, p, seg)
	case sub == "protected_tags" && r.Method == http.MethodGet:
		page(w, r, p.ProtectedTags)
	case sub == "protected_tags" && r.Method == http.MethodPost:
		s.postProtectedTag(w, r, p)
	case seg[0] == "pipeline_schedules":
		s.schedulesAPI(w, r, p, seg)
	case seg[0] == "deploy_keys":
		s.deployKeysAPI(w, r, p, seg)
	case sub == "hooks" && r.Method == http.MethodGet:
		page(w, r, p.Hooks)
	case sub == "members" && r.Method == http.MethodGet:
		page(w, r, p.Members)
	case sub == "members" && r.Method == http.MethodPost:
		s.addMember(w, r, p)
	case len(seg) == 2 && seg[0] == "members" && r.Method == http.MethodGet:
		s.getMember(w, p, seg[1])
	case len(seg) == 2 && seg[0] == "members" && r.Method == http.MethodPut:
		s.updateMember(w, r, p, seg[1])
	case sub == "merge_requests" && r.Method == http.MethodGet:
		s.mergeRequestsAPI(w, r, p)
	default:
		notFound(w, "")
	}
}

func (s *Server) addMember(w http.ResponseWriter, r *http.Request, p *Project) {
	s.count(r, "members")
	body := decode(r)
	for _, u := range s.users {
		if u.ID == num(body, "user_id") {
			m := gitlab.Member{ID: u.ID, Username: u.Username, State: u.State, AccessLevel: num(body, "access_level")}
			if e := str(body, "expires_at"); e != "" {
				m.ExpiresAt = &e
			}
			p.Members = append(p.Members, m)
			writeJSON(w, http.StatusCreated, m)
			return
		}
	}
	notFound(w, "User")
}

func (s *Server) updateMember(w http.ResponseWriter, r *http.Request, p *Project, idText string) {
	id, _ := strconv.Atoi(idText)
	for i := range p.Members {
		if p.Members[i].ID != id {
			continue
		}
		s.count(r, "members")
		body := decode(r)
		p.Members[i].AccessLevel = num(body, "access_level")
		p.Members[i].ExpiresAt = nil
		if expiry := str(body, "expires_at"); expiry != "" {
			p.Members[i].ExpiresAt = &expiry
		}
		writeJSON(w, http.StatusOK, p.Members[i])
		return
	}
	notFound(w, "Member")
}

func levelOr(body map[string]any, k string, def int) int {
	if _, ok := body[k]; ok {
		return num(body, k)
	}
	return def
}

func (s *Server) variablesAPI(w http.ResponseWriter, r *http.Request, p *Project, seg []string) {
	scope := func(body map[string]any) string {
		if sc := str(body, "environment_scope"); sc != "" {
			return sc
		}
		return "*"
	}
	switch {
	case len(seg) == 1 && r.Method == http.MethodGet:
		out := make([]gitlab.Variable, len(p.Variables))
		for i, v := range p.Variables {
			if v.Hidden {
				v.Value = nil
			}
			out[i] = v
		}
		page(w, r, out)
	case len(seg) == 1 && r.Method == http.MethodPost:
		s.count(r, "variables")
		body := decode(r)
		key, sc := str(body, "key"), scope(body)
		for _, v := range p.Variables {
			if v.Key == key && v.EnvironmentScope == sc {
				writeJSON(w, http.StatusBadRequest, map[string]any{"message": map[string]any{"key": []string{"(" + key + ") has already been taken"}}})
				return
			}
		}
		p.Variables = append(p.Variables, variableFrom(key, sc, body, boolean(body, "masked_and_hidden")))
		writeJSON(w, http.StatusCreated, map[string]any{"key": key})
	case len(seg) == 2 && r.Method == http.MethodPut:
		s.updateVariable(w, r, p, seg[1])
	default:
		notFound(w, "")
	}
}

func variableFrom(key, scope string, body map[string]any, hidden bool) gitlab.Variable {
	val := str(body, "value")
	v := gitlab.Variable{
		Key: key, Value: &val, VariableType: str(body, "variable_type"), EnvironmentScope: scope,
		Protected: boolean(body, "protected"), Masked: boolean(body, "masked") || hidden, Raw: boolean(body, "raw"), Hidden: hidden,
	}
	if v.VariableType == "" {
		v.VariableType = "env_var"
	}
	if d, ok := body["description"].(string); ok {
		v.Description = &d
	}
	return v
}

func (s *Server) protectedAPI(w http.ResponseWriter, r *http.Request, p *Project, seg []string) {
	switch {
	case len(seg) == 1 && r.Method == http.MethodGet:
		for i := range p.Protected {
			s.protectionIDs(&p.Protected[i])
		}
		page(w, r, p.Protected)
	case len(seg) == 1 && r.Method == http.MethodPost:
		s.count(r, "protected_branches")
		body := decode(r)
		name := str(body, "name")
		if hasProtection(p, name) {
			writeJSON(w, http.StatusConflict, map[string]any{"message": "Protected branch '" + name + "' already exists"})
			return
		}
		b := gitlab.ProtectedBranch{
			ID: s.id(), Name: name, AllowForcePush: boolean(body, "allow_force_push"),
			CodeOwnerApprovalRequired: boolean(body, "code_owner_approval_required"),
			PushAccessLevels:          []gitlab.AccessLevel{{AccessLevel: levelOr(body, "push_access_level", 40)}},
			MergeAccessLevels:         []gitlab.AccessLevel{{AccessLevel: levelOr(body, "merge_access_level", 40)}},
			UnprotectAccessLevels:     []gitlab.AccessLevel{{AccessLevel: levelOr(body, "unprotect_access_level", 40)}},
		}
		s.protectionIDs(&b)
		p.Protected = append(p.Protected, b)
		writeJSON(w, http.StatusCreated, b)
	case len(seg) == 2:
		name := unescape(seg[1])
		i := slices.IndexFunc(p.Protected, func(b gitlab.ProtectedBranch) bool { return b.Name == name })
		if i < 0 {
			notFound(w, "Protected Branch")
			return
		}
		switch r.Method {
		case http.MethodDelete:
			s.count(r, "protected_branch")
			p.Protected = slices.Delete(p.Protected, i, i+1)
			w.WriteHeader(http.StatusNoContent)
		case http.MethodPatch:
			s.count(r, "protected_branch")
			body := decode(r)
			if _, ok := body["allow_force_push"]; ok {
				if err := s.patchProtection(&p.Protected[i], body); err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]any{"message": err.Error()})
					return
				}
			}
			writeJSON(w, http.StatusOK, p.Protected[i])
		default:
			writeJSON(w, http.StatusOK, p.Protected[i])
		}
	default:
		notFound(w, "")
	}
}

func (s *Server) schedulesAPI(w http.ResponseWriter, r *http.Request, p *Project, seg []string) {
	find := func(id string) int {
		n, _ := strconv.Atoi(id)
		return slices.IndexFunc(p.Schedules, func(sc gitlab.Schedule) bool { return sc.ID == n })
	}
	if len(seg) >= 3 && seg[2] == "variables" {
		s.scheduleVariableAPI(w, r, p, seg, find(seg[1]))
		return
	}
	switch {
	case len(seg) == 1 && r.Method == http.MethodGet:
		out := make([]gitlab.Schedule, len(p.Schedules))
		for i, sc := range p.Schedules {
			sc.Variables = nil // the list endpoint leaves variables out
			out[i] = sc
		}
		page(w, r, out)
	case len(seg) == 1 && r.Method == http.MethodPost:
		s.count(r, "pipeline_schedules")
		body := decode(r)
		ref := str(body, "ref")
		if !strings.HasPrefix(ref, "refs/") {
			ref = "refs/heads/" + ref
		}
		sc := gitlab.Schedule{ID: s.id(), Description: str(body, "description"), Ref: ref, Cron: str(body, "cron"),
			CronTimezone: str(body, "cron_timezone"), Active: boolean(body, "active")}
		sc.Inputs = scheduleInputs(body, nil)
		p.Schedules = append(p.Schedules, sc)
		writeJSON(w, http.StatusCreated, sc)
	case len(seg) == 2 && r.Method == http.MethodGet:
		i := find(seg[1])
		if i < 0 {
			notFound(w, "Pipeline Schedule")
			return
		}
		sc := p.Schedules[i]
		if sc.Variables == nil {
			sc.Variables = []gitlab.ScheduleVariable{}
		}
		writeJSON(w, http.StatusOK, sc)
	case len(seg) == 2 && r.Method == http.MethodPut:
		i := find(seg[1])
		if i < 0 {
			notFound(w, "Pipeline Schedule")
			return
		}
		s.count(r, "pipeline_schedules")
		body := decode(r)
		if _, ok := body["cron_timezone"]; ok {
			p.Schedules[i].CronTimezone = str(body, "cron_timezone")
		}
		p.Schedules[i].Active = boolean(body, "active")
		p.Schedules[i].Inputs = scheduleInputs(body, p.Schedules[i].Inputs)
		writeJSON(w, http.StatusOK, p.Schedules[i])

	default:
		notFound(w, "")
	}
}

func (s *Server) scheduleVariableAPI(w http.ResponseWriter, r *http.Request, p *Project, seg []string, i int) {
	if i < 0 {
		notFound(w, "Pipeline Schedule")
		return
	}
	switch {
	case len(seg) == 3 && r.Method == http.MethodPost:
		s.count(r, "pipeline_schedule_variables")
		if s.FailScheduleVariables > 0 {
			s.FailScheduleVariables--
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"message": "temporarily unavailable"})
			return
		}
		body := decode(r)
		v := gitlab.ScheduleVariable{Key: str(body, "key"), Value: str(body, "value"), VariableType: str(body, "variable_type")}
		if v.VariableType == "" {
			v.VariableType = "env_var"
		}
		p.Schedules[i].Variables = append(p.Schedules[i].Variables, v)
		writeJSON(w, http.StatusCreated, v)
	case len(seg) == 4 && r.Method == http.MethodPut:
		key := unescape(seg[3])
		for j := range p.Schedules[i].Variables {
			v := &p.Schedules[i].Variables[j]
			if v.Key != key {
				continue
			}
			s.count(r, "pipeline_schedule_variables")
			body := decode(r)
			v.Value, v.VariableType = str(body, "value"), str(body, "variable_type")
			writeJSON(w, http.StatusOK, v)
			return
		}
		notFound(w, "Pipeline Schedule Variable")
	default:
		notFound(w, "")
	}
}

func (s *Server) deployKeysAPI(w http.ResponseWriter, r *http.Request, p *Project, seg []string) {
	switch {
	case len(seg) == 1 && r.Method == http.MethodGet:
		var out []gitlab.DeployKey
		for _, id := range p.DeployKeys {
			for _, k := range s.keys {
				if k.ID == id {
					out = append(out, *k)
				}
			}
		}
		page(w, r, out)
	case len(seg) == 1 && r.Method == http.MethodPost:
		s.count(r, "deploy_keys")
		body := decode(r)
		key := str(body, "key")
		for _, k := range s.keys {
			if gitlab.SameKey(k.Key, key) {
				// GitLab joins a key it already knows to the project.
				p.DeployKeys = append(p.DeployKeys, k.ID)
				writeJSON(w, http.StatusCreated, k)
				return
			}
		}
		k := &gitlab.DeployKey{ID: s.id(), Title: str(body, "title"), Key: key, CanPush: boolean(body, "can_push")}
		if e := str(body, "expires_at"); e != "" {
			k.ExpiresAt = &e
		}
		s.keys = append(s.keys, k)
		p.DeployKeys = append(p.DeployKeys, k.ID)
		writeJSON(w, http.StatusCreated, k)
	default:
		notFound(w, "")
	}
}

func scheduleInputs(body map[string]any, existing []gitlab.ScheduleInput) []gitlab.ScheduleInput {
	for _, raw := range arrayOf(body["inputs"]) {
		input, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := str(input, "name")
		i := slices.IndexFunc(existing, func(v gitlab.ScheduleInput) bool { return v.Name == name })
		if boolean(input, "destroy") {
			if i >= 0 {
				existing = slices.Delete(existing, i, i+1)
			}
			continue
		}
		value, _ := json.Marshal(input["value"])
		v := gitlab.ScheduleInput{Name: name, Value: value}
		if i >= 0 {
			existing[i] = v
		} else {
			existing = append(existing, v)
		}
	}
	return existing
}
func arrayOf(value any) []any { out, _ := value.([]any); return out }

func (s *Server) mergeRequestsAPI(w http.ResponseWriter, r *http.Request, p *Project) {

	n := p.OpenMRs
	if branch := r.URL.Query().Get("source_branch"); branch != "" && p.OpenMRBranches != nil {
		n = 0
		for _, name := range p.OpenMRBranches {
			if name == branch {
				n++
			}
		}
	}
	w.Header().Set("X-Total", strconv.Itoa(n))
	count := n
	if limit, err := strconv.Atoi(r.URL.Query().Get("per_page")); err == nil && count > limit {
		count = limit
	}
	out := make([]map[string]any, count)
	for i := range out {
		out[i] = map[string]any{}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getMember(w http.ResponseWriter, p *Project, idText string) {

	id, _ := strconv.Atoi(idText)
	for _, member := range p.Members {
		if member.ID == id {
			writeJSON(w, http.StatusOK, member)
			return
		}
	}
	notFound(w, "Member")
}

func (s *Server) postProtectedTag(w http.ResponseWriter, r *http.Request, p *Project) {

	s.count(r, "protected_tags")
	body := decode(r)
	name := str(body, "name")
	if slices.ContainsFunc(p.ProtectedTags, func(t gitlab.ProtectedTag) bool { return t.Name == name }) {
		writeJSON(w, http.StatusConflict, map[string]any{"message": "Protected tag '" + name + "' already exists"})
		return
	}
	t := gitlab.ProtectedTag{Name: name, CreateAccessLevels: []gitlab.AccessLevel{{AccessLevel: levelOr(body, "create_access_level", 40)}}}
	p.ProtectedTags = append(p.ProtectedTags, t)
	writeJSON(w, http.StatusCreated, t)
}

func (s *Server) updateVariable(w http.ResponseWriter, r *http.Request, p *Project, keyText string) {
	s.count(r, "variable")

	body := decode(r)
	key := unescape(keyText)
	sc := r.URL.Query().Get("filter[environment_scope]")
	if sc == "" {
		sc = "*"
	}
	for i, v := range p.Variables {
		if v.Key == key && v.EnvironmentScope == sc {
			nv := variableFrom(key, sc, body, v.Hidden)
			if _, ok := body["description"]; !ok {
				nv.Description = v.Description
			}
			p.Variables[i] = nv
			writeJSON(w, http.StatusOK, map[string]any{"key": key})
			return
		}
	}
	notFound(w, "Variable")
}

func (s *Server) repositoryAPI(w http.ResponseWriter, p *Project, seg []string) {
	switch seg[1] {
	case "branches", "tags":
		kind := map[string]string{"branches": "refs/heads/", "tags": "refs/tags/"}[seg[1]]
		if s.Ref(p, kind+unescape(seg[2])) == "" {
			notFound(w, "Branch")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"name": unescape(seg[2])})
	case "commits":
		ref := unescape(seg[2])
		if _, err := s.git(p, "cat-file", "-e", ref+"^{commit}"); err != nil {
			notFound(w, "Commit")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": ref})
	default:
		notFound(w, "")
	}
}

func (s *Server) protectionIDs(b *gitlab.ProtectedBranch) {
	if b.UnprotectAccessLevels == nil {
		b.UnprotectAccessLevels = []gitlab.AccessLevel{{AccessLevel: 40}}
	}
	for _, levels := range [][]gitlab.AccessLevel{b.PushAccessLevels, b.MergeAccessLevels, b.UnprotectAccessLevels} {
		for i := range levels {
			if levels[i].ID == 0 {
				levels[i].ID = s.id()
			}
		}
	}
}
func (s *Server) patchProtection(b *gitlab.ProtectedBranch, body map[string]any) error {
	updated := *b
	for _, entry := range []struct {
		name   string
		levels *[]gitlab.AccessLevel
	}{
		{"allowed_to_push", &updated.PushAccessLevels}, {"allowed_to_merge", &updated.MergeAccessLevels}, {"allowed_to_unprotect", &updated.UnprotectAccessLevels},
	} {
		if raw, ok := body[entry.name]; ok {
			levels, err := s.patchAccessLevels(*entry.levels, arrayOf(raw))
			if err != nil {
				return err
			}
			*entry.levels = levels
		}
	}
	if _, ok := body["allow_force_push"]; ok {
		updated.AllowForcePush = boolean(body, "allow_force_push")
	}
	if _, ok := body["code_owner_approval_required"]; ok {
		updated.CodeOwnerApprovalRequired = boolean(body, "code_owner_approval_required")
	}
	*b = updated
	return nil
}
func (s *Server) patchAccessLevels(existing []gitlab.AccessLevel, changes []any) ([]gitlab.AccessLevel, error) {
	levels := append([]gitlab.AccessLevel(nil), existing...)
	for _, raw := range changes {
		change, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid access entry")
		}
		if id := num(change, "id"); id != 0 {
			i := slices.IndexFunc(levels, func(level gitlab.AccessLevel) bool { return level.ID == id })
			if i < 0 {
				return nil, fmt.Errorf("unknown access entry")
			}
			if boolean(change, "_destroy") {
				levels = slices.Delete(levels, i, i+1)
			} else {
				levels[i].AccessLevel = num(change, "access_level")
			}
		} else {
			levels = append(levels, gitlab.AccessLevel{ID: s.id(), AccessLevel: num(change, "access_level")})
		}
	}
	return levels, nil
}
