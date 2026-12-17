package netbox

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

type fieldKind int

const (
	kindValue       fieldKind = iota
	kindRef                   // one object of Target
	kindRefList               // objects of Target
	kindGeneric               // <name>_type + <name>_id
	kindGenericList           // [{object_type, object_id}]
	kindFile                  // a file in NetBox's media, uploaded as multipart
	kindChoice
	kindJSON
	kindCustom
	kindSet
	kindRearPorts
	kindCustomDefault
)

type genField struct {
	Name   string
	Kind   fieldKind
	Target string
}

type genModel struct {
	ContentType string
	Fields      []genField
}

// Field is one writable field of a model.
type Field = genField

// Model is how one endpoint is moved.
type Model struct {
	Endpoint    string // "dcim/interfaces"
	ContentType string // "dcim.interface"
	Fields      []Field
	// Key names the fields that identify an object on both sides; a name
	// starting with "!" must be set, or the object has no key.
	Key []string
	// Skip, when set, is why the endpoint is not moved.
	Skip string
	// Deferred fields close reference cycles; they are written in a second pass.
	Deferred map[string]bool
	// Query is added to every list request.
	Query string
}

// Field returns the named field.
func (m *Model) Field(name string) (Field, bool) {
	for _, f := range m.Fields {
		if f.Name == name {
			return f, true
		}
	}
	return Field{}, false
}

// skipped endpoints belong to the destination installation or have no data to move.
var skipped = map[string]string{ //nolint:gosec // G101: endpoint names and reasons, not credentials
	"users/users":                "users come from the destination's LDAP and installer",
	"users/groups":               "owned by the destination",
	"users/permissions":          "owned by the destination",
	"users/tokens":               "owned by the destination",
	"core/data-sources":          "remote data sources point at the source's surroundings",
	"extras/webhooks":            "point at the source's surroundings",
	"extras/event-rules":         "point at the source's surroundings",
	"extras/notifications":       "per-user state",
	"extras/notification-groups": "per-user state",
	"extras/subscriptions":       "per-user state",
	"extras/bookmarks":           "per-user state",
	"extras/table-configs":       "per-user state",
	"dcim/cable-terminations":    "carried by dcim/cables",
}

// dropped fields are not compared or written: they name source users or
// source-only machinery.
var dropped = map[string][]string{
	"ipam/asns":                      {"sites"},
	"dcim/rear-ports":                {"front_ports"},
	"dcim/rear-port-templates":       {"front_ports"},
	"extras/config-context-profiles": {"data_source"},
	"dcim/modules":                   {"adopt_components", "replicate_components"},
	// Reverse sides of relations the other model carries.
	"circuits/circuits":       {"assignments"},
	"circuits/providers":      {"accounts"},
	"dcim/module-bays":        {"installed_module"},
	"dcim/rack-reservations":  {"user"},
	"extras/journal-entries":  {"created_by"},
	"extras/saved-filters":    {"user"},
	"extras/config-contexts":  {"data_source", "data_file", "auto_sync_enabled"},
	"extras/config-templates": {"data_source", "data_file", "auto_sync_enabled"},
	"extras/export-templates": {"data_source", "data_file", "auto_sync_enabled"},
	// Members are users and groups, which the destination owns.
	"users/owners": {"users", "user_groups"},
}

// memberships are dropped fields that name users or user groups, which are not
// moved; a run lists them as not moved so nobody expects them on the destination.
var memberships = map[string][]string{
	"users/owners": {"users", "user_groups"},
}

// files are fields NetBox stores as an uploaded file and returns as its URL.
var files = map[string][]string{
	"extras/image-attachments": {"image"},
	"dcim/device-types":        {"front_image", "rear_image"},
}

// refFixes are references the OpenAPI document types as plain integers.
var refFixes = map[string]map[string]string{
	"dcim/inventory-items":          {"parent": "dcim/inventory-items"},
	"dcim/inventory-item-templates": {"parent": "dcim/inventory-item-templates"},
	"ipam/vlan-translation-rules":   {"policy": "ipam/vlan-translation-policies"},
}

var deferred = map[string][]string{
	"extras/custom-fields":            {"default"},
	"dcim/devices":                    {"primary_ip4", "primary_ip6", "oob_ip"},
	"dcim/virtual-device-contexts":    {"primary_ip4", "primary_ip6"},
	"virtualization/virtual-machines": {"primary_ip4", "primary_ip6"},
	"dcim/virtual-chassis":            {"master"},
	"dcim/interfaces":                 {"primary_mac_address"},
	"virtualization/interfaces":       {"primary_mac_address"},
	"dcim/module-bays":                {"module"},
}

// genericTargets are what a generic field may point at, for ordering; "*" is any model.
var genericTargets = map[string]map[string][]string{
	"ipam/ip-addresses":                  {"assigned_object": {"dcim/interfaces", "virtualization/interfaces", "ipam/fhrp-groups"}},
	"dcim/mac-addresses":                 {"assigned_object": {"dcim/interfaces", "virtualization/interfaces"}},
	"ipam/prefixes":                      {"scope": {"dcim/regions", "dcim/site-groups", "dcim/sites", "dcim/locations"}},
	"virtualization/clusters":            {"scope": {"dcim/regions", "dcim/site-groups", "dcim/sites", "dcim/locations"}},
	"wireless/wireless-lans":             {"scope": {"dcim/regions", "dcim/site-groups", "dcim/sites", "dcim/locations"}},
	"ipam/vlan-groups":                   {"scope": {"dcim/regions", "dcim/site-groups", "dcim/sites", "dcim/locations", "dcim/racks", "virtualization/cluster-groups", "virtualization/clusters"}},
	"ipam/fhrp-group-assignments":        {"interface": {"dcim/interfaces", "virtualization/interfaces"}},
	"vpn/tunnel-terminations":            {"termination": {"dcim/interfaces", "virtualization/interfaces"}},
	"vpn/l2vpn-terminations":             {"assigned_object": {"dcim/interfaces", "virtualization/interfaces", "ipam/vlans"}},
	"ipam/services":                      {"parent_object": {"dcim/devices", "virtualization/virtual-machines", "ipam/fhrp-groups"}},
	"circuits/circuit-terminations":      {"termination": {"dcim/regions", "dcim/site-groups", "dcim/sites", "dcim/locations", "circuits/provider-networks"}},
	"circuits/circuit-group-assignments": {"member": {"circuits/circuits", "circuits/virtual-circuits"}},
	"dcim/inventory-items": {"component": {"dcim/console-ports", "dcim/console-server-ports", "dcim/front-ports",
		"dcim/interfaces", "dcim/power-outlets", "dcim/power-ports", "dcim/rear-ports"}},
	"dcim/inventory-item-templates": {"component": {"dcim/console-port-templates", "dcim/console-server-port-templates",
		"dcim/front-port-templates", "dcim/interface-templates", "dcim/power-outlet-templates",
		"dcim/power-port-templates", "dcim/rear-port-templates"}},
	"dcim/cables": {
		"a_terminations": {"dcim/console-ports", "dcim/console-server-ports", "dcim/front-ports", "dcim/interfaces",
			"dcim/power-outlets", "dcim/power-ports", "dcim/rear-ports", "dcim/power-feeds", "circuits/circuit-terminations"},
		"b_terminations": {"dcim/console-ports", "dcim/console-server-ports", "dcim/front-ports", "dcim/interfaces",
			"dcim/power-outlets", "dcim/power-ports", "dcim/rear-ports", "dcim/power-feeds", "circuits/circuit-terminations"},
	},
	"extras/image-attachments":    {"object": {"*"}},
	"extras/journal-entries":      {"assigned_object": {"*"}},
	"tenancy/contact-assignments": {"object": {"*"}},
}

var (
	component     = []string{"!device", "!name"}
	vmComponent   = []string{"!virtual_machine", "!name"}
	typeComponent = []string{"device_type", "module_type", "!name"}
	bySlug        = []string{"!slug"}
	byName        = []string{"!name"}
	treeSlug      = []string{"parent", "!slug"}
)

// keys are natural keys, after NetBox's unique constraints where they exist.
var keys = map[string][]string{
	"dcim/cable-bundles":                    byName,
	"dcim/rack-groups":                      bySlug,
	"extras/config-context-profiles":        byName,
	"users/owner-groups":                    byName,
	"users/owners":                          byName,
	"virtualization/virtual-machine-types":  bySlug,
	"circuits/circuit-group-assignments":    {"!group", "!member"},
	"circuits/circuit-groups":               bySlug,
	"circuits/circuit-terminations":         {"!circuit", "!term_side"},
	"circuits/circuit-types":                bySlug,
	"circuits/circuits":                     {"!provider", "!cid"},
	"circuits/provider-accounts":            {"!provider", "!account"},
	"circuits/provider-networks":            {"!provider", "!name"},
	"circuits/providers":                    bySlug,
	"circuits/virtual-circuit-terminations": {"!virtual_circuit", "!interface"},
	"circuits/virtual-circuit-types":        bySlug,
	"circuits/virtual-circuits":             {"!provider_network", "!cid"},
	"dcim/cables":                           {"!a_terminations", "!b_terminations"},
	"dcim/console-port-templates":           typeComponent,
	"dcim/console-ports":                    component,
	"dcim/console-server-port-templates":    typeComponent,
	"dcim/console-server-ports":             component,
	"dcim/device-bay-templates":             typeComponent,
	"dcim/device-bays":                      component,
	"dcim/device-roles":                     bySlug,
	"dcim/device-types":                     {"!manufacturer", "!slug"},
	"dcim/devices":                          {"site", "tenant", "!name"},
	"dcim/front-port-templates":             typeComponent,
	"dcim/front-ports":                      component,
	"dcim/interface-templates":              typeComponent,
	"dcim/interfaces":                       component,
	"dcim/inventory-item-roles":             bySlug,
	"dcim/inventory-item-templates":         {"!device_type", "parent", "!name"},
	"dcim/inventory-items":                  {"!device", "parent", "!name"},
	"dcim/locations":                        {"!site", "parent", "!slug"},
	"dcim/mac-addresses":                    {"!mac_address", "assigned_object"},
	"dcim/manufacturers":                    bySlug,
	"dcim/module-bay-templates":             typeComponent,
	"dcim/module-bays":                      {"!device", "module", "!name"},
	"dcim/module-type-profiles":             byName,
	"dcim/module-types":                     {"!manufacturer", "!model"},
	"dcim/modules":                          {"!device", "!module_bay"},
	"dcim/platforms":                        bySlug,
	"dcim/power-feeds":                      {"!power_panel", "!name"},
	"dcim/power-outlet-templates":           typeComponent,
	"dcim/power-outlets":                    component,
	"dcim/power-panels":                     {"!site", "!name"},
	"dcim/power-port-templates":             typeComponent,
	"dcim/power-ports":                      component,
	"dcim/rack-reservations":                {"!rack", "!units"},
	"dcim/rack-roles":                       bySlug,
	"dcim/rack-types":                       {"!manufacturer", "!slug"},
	"dcim/racks":                            {"!site", "location", "!name"},
	"dcim/rear-port-templates":              typeComponent,
	"dcim/rear-ports":                       component,
	"dcim/regions":                          treeSlug,
	"dcim/site-groups":                      treeSlug,
	"dcim/sites":                            bySlug,
	"dcim/virtual-chassis":                  byName,
	"dcim/virtual-device-contexts":          {"!device", "!name"},
	"extras/config-contexts":                byName,
	"extras/config-templates":               byName,
	"extras/custom-field-choice-sets":       byName,
	"extras/custom-fields":                  byName,
	"extras/custom-links":                   byName,
	"extras/export-templates":               {"object_types", "!name"},
	"extras/image-attachments":              {"!object", "!name"},
	"extras/journal-entries":                {"!assigned_object", "kind", "!comments"},
	"extras/saved-filters":                  bySlug,
	"extras/tags":                           bySlug,
	"ipam/aggregates":                       {"!prefix"},
	"ipam/asn-ranges":                       bySlug,
	"ipam/asns":                             {"!asn"},
	"ipam/fhrp-group-assignments":           {"!group", "!interface"},
	"ipam/fhrp-groups":                      {"!protocol", "!group_id", "name"},
	"ipam/ip-addresses":                     {"vrf", "!address", "assigned_object"},
	"ipam/ip-ranges":                        {"vrf", "!start_address", "!end_address"},
	"ipam/prefixes":                         {"vrf", "!prefix"},
	"ipam/rirs":                             bySlug,
	"ipam/roles":                            bySlug,
	"ipam/route-targets":                    {"!name"},
	"ipam/service-templates":                byName,
	"ipam/services":                         {"!parent_object", "!protocol", "!name"},
	"ipam/vlan-groups":                      {"scope", "!slug"},
	"ipam/vlan-translation-policies":        byName,
	"ipam/vlan-translation-rules":           {"!policy", "!local_vid"},
	"ipam/vlans":                            {"group", "site", "!vid"},
	"ipam/vrfs":                             {"!name", "rd"},
	"tenancy/contact-assignments":           {"!object", "!contact", "role"},
	"tenancy/contact-groups":                treeSlug,
	"tenancy/contact-roles":                 bySlug,
	"tenancy/contacts":                      byName,
	"tenancy/tenant-groups":                 treeSlug,
	"tenancy/tenants":                       bySlug,
	"virtualization/cluster-groups":         bySlug,
	"virtualization/cluster-types":          bySlug,
	"virtualization/clusters":               {"group", "!name"},
	"virtualization/interfaces":             vmComponent,
	"virtualization/virtual-disks":          vmComponent,
	"virtualization/virtual-machines":       {"cluster", "tenant", "!name"},
	"vpn/ike-policies":                      byName,
	"vpn/ike-proposals":                     byName,
	"vpn/ipsec-policies":                    byName,
	"vpn/ipsec-profiles":                    byName,
	"vpn/ipsec-proposals":                   byName,
	"vpn/l2vpn-terminations":                {"!l2vpn", "!assigned_object"},
	"vpn/l2vpns":                            bySlug,
	"vpn/tunnel-groups":                     bySlug,
	"vpn/tunnel-terminations":               {"!tunnel", "!termination"},
	"vpn/tunnels":                           byName,
	"wireless/wireless-lan-groups":          treeSlug,
	"wireless/wireless-lans":                {"group", "!ssid"},
	"wireless/wireless-links":               {"!interface_a", "!interface_b"},
}

var queries = map[string]string{
	"dcim/devices":                    "exclude=config_context",
	"virtualization/virtual-machines": "exclude=config_context",
}

// readOnly are listed by /api/ but hold nothing to move.
var readOnly = map[string]bool{
	"core/background-queues": true, "core/background-tasks": true, "core/background-workers": true,
	"core/data-files": true, "core/jobs": true, "core/object-changes": true, "core/object-types": true,
	"dcim/connected-device": true, "extras/dashboard": true, "extras/object-types": true,
	"extras/scripts/upload": true, "dcim/cable-terminations": true,
	"extras/scripts": true, "extras/tagged-objects": true, "users/config": true, "plugins/installed-plugins": true,
}

// Registry is the ordered set of models for one source NetBox version.
type Registry struct {
	Version string
	Models  []*Model // in creation order
	byEP    map[string]*Model
	byCT    map[string]*Model
}

// Model returns the model of an endpoint, or nil.
func (r *Registry) Model(endpoint string) *Model { return r.byEP[endpoint] }

// ByContentType returns the model of "app.model", or nil.
func (r *Registry) ByContentType(ct string) *Model { return r.byCT[ct] }

// Known reports whether endpoint is in the registry or holds no data.
func (r *Registry) Known(endpoint string) bool { return r.byEP[endpoint] != nil || readOnly[endpoint] }

func modelFields(ep string, fields []Field) []Field {
	out := make([]Field, 0, len(fields))
	for _, f := range fields {
		if slices.Contains(dropped[ep], f.Name) {
			continue
		}
		if t, ok := refFixes[ep][f.Name]; ok {
			f.Kind, f.Target = kindRef, t
		}
		if slices.Contains(files[ep], f.Name) {
			f.Kind = kindFile
		}
		if f.Name == "rear_ports" {
			f.Kind, f.Target = kindRearPorts, strings.Replace(ep, "front-", "rear-", 1)
		}
		out = append(out, f)
	}
	return out
}

// NewRegistry builds the registry for a source of NetBox major.minor version.
func NewRegistry(version string) (*Registry, error) {
	models := generated
	if atLeast46(version) {
		models = generated46
	} else if version != generatedVersion {
		return nil, fmt.Errorf("source NetBox %s is not supported: expected %s or 4.6 and newer", version, generatedVersion)
	}
	r := &Registry{Version: version, byEP: map[string]*Model{}, byCT: map[string]*Model{}}
	for ep, g := range models {
		m := &Model{Endpoint: ep, ContentType: g.ContentType, Skip: skipped[ep], Query: queries[ep], Deferred: map[string]bool{}}
		m.Fields = modelFields(ep, g.Fields)
		for _, f := range deferred[ep] {
			m.Deferred[f] = true
		}
		if m.Skip == "" {
			k, ok := keys[ep]
			if !ok {
				return nil, fmt.Errorf("registry: %s has no natural key", ep)
			}
			m.Key = k
		}
		r.byEP[ep] = m
		r.byCT[m.ContentType] = m
	}
	order, err := r.order()
	if err != nil {
		return nil, err
	}
	r.Models = order
	return r, nil
}

// deps are the endpoints m needs before it is created: references other than
// deferred ones and itself (trees are ordered within the endpoint).
func (r *Registry) deps(m *Model) []string {
	set := map[string]bool{}
	for _, f := range m.Fields {
		if m.Deferred[f.Name] {
			continue
		}
		switch f.Kind {
		case kindRef, kindRefList, kindRearPorts:
			set[f.Target] = true
		case kindGeneric, kindGenericList:
			for _, t := range genericTargets[m.Endpoint][f.Name] {
				if t != "*" {
					set[t] = true
					continue
				}
				for ep := range r.byEP {
					if !hasStar(ep) {
						set[ep] = true
					}
				}
			}
		}
	}
	var out []string
	for t := range set {
		if t != m.Endpoint && r.byEP[t] != nil && r.byEP[t].Skip == "" {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

func hasStar(ep string) bool {
	for _, ts := range genericTargets[ep] {
		for _, t := range ts {
			if t == "*" {
				return true
			}
		}
	}
	return false
}

// order sorts the moved models topologically, alphabetically among equals.
func (r *Registry) order() ([]*Model, error) {
	pending := map[string][]string{}
	for ep, m := range r.byEP {
		if m.Skip == "" {
			pending[ep] = r.deps(m)
		}
	}
	var out []*Model
	done := map[string]bool{}
	for len(pending) > 0 {
		ready := readyEndpoints(pending, done)
		if len(ready) == 0 {
			var left []string
			for ep := range pending {
				left = append(left, ep)
			}
			sort.Strings(left)
			return nil, fmt.Errorf("registry: reference cycle among %s", strings.Join(left, ", "))
		}
		for _, ep := range ready {
			out = append(out, r.byEP[ep])
			done[ep] = true
			delete(pending, ep)
		}
	}
	for _, ep := range sortedEndpoints(r.byEP) {
		if r.byEP[ep].Skip != "" {
			out = append(out, r.byEP[ep])
		}
	}
	return out, nil
}

// readyEndpoints are the pending endpoints whose dependencies are all done, sorted.
func readyEndpoints(pending map[string][]string, done map[string]bool) []string {
	var ready []string
	for ep, ds := range pending {
		if !slices.ContainsFunc(ds, func(d string) bool { return !done[d] }) {
			ready = append(ready, ep)
		}
	}
	sort.Strings(ready)
	return ready
}

func sortedEndpoints(m map[string]*Model) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// RefTarget is the endpoint a reference field points at, "" for other fields;
// list tells a list of references from a single one.
func (f genField) RefTarget() (target string, list bool) {
	switch f.Kind {
	case kindRef:
		return f.Target, false
	case kindRefList:
		return f.Target, true
	}
	return "", false
}

// IsFile reports a field that holds an uploaded file.
func (f genField) IsFile() bool { return f.Kind == kindFile }

// IsGeneric reports a <name>_type/<name>_id pair; list, a list of {object_type, object_id}.
func (f genField) IsGeneric() (generic, list bool) {
	return f.Kind == kindGeneric || f.Kind == kindGenericList, f.Kind == kindGenericList
}
