package netboxtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ftarasenko/koc/internal/netbox"
)

// templates are what creating a device or module copies into components.
var templates = map[string]string{
	"dcim/console-port-templates":        "dcim/console-ports",
	"dcim/console-server-port-templates": "dcim/console-server-ports",
	"dcim/power-port-templates":          "dcim/power-ports",
	"dcim/power-outlet-templates":        "dcim/power-outlets",
	"dcim/interface-templates":           "dcim/interfaces",
	"dcim/rear-port-templates":           "dcim/rear-ports",
	"dcim/device-bay-templates":          "dcim/device-bays",
	"dcim/module-bay-templates":          "dcim/module-bays",
}

func display(o netbox.Object) string {
	for _, k := range []string{"name", "address", "prefix", "model", "label", "ssid", "cid", "comments"} {
		if v, ok := o[k]; ok && v != nil {
			return fmt.Sprint(v)
		}
	}
	return fmt.Sprint(o["id"])
}

type badRequestError map[string]any

func (b badRequestError) Error() string { return fmt.Sprint(map[string]any(b)) }

func (s *Server) failing(endpoint string) bool {
	if s.FailWrites[endpoint] > 0 {
		s.FailWrites[endpoint]--
		return true
	}
	return false
}

func (s *Server) create(w http.ResponseWriter, r *http.Request, endpoint string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failing(endpoint) {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "injected failure"})
		return
	}
	body, err := s.readBody(r, endpoint)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	replicate := body["replicate_components"] != false
	delete(body, "replicate_components")
	if endpoint == "dcim/rack-reservations" && body["user"] == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"user": []string{"This field is required."}})
		return
	}
	// NetBox 4.6 takes no null for a choice field that has no null choice
	for _, f := range [...]string{"mode", "base_choices"} {
		if v, ok := body[f]; ok && v == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{f: []string{"This field may not be blank."}})
			return
		}
	}
	obj := netbox.Object{}
	if err := s.apply(endpoint, obj, body); err != nil {
		writeJSON(w, http.StatusBadRequest, err)
		return
	}
	if endpoint == "dcim/modules" && replicate && s.placeholderWithoutPosition(obj) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"non_field_errors": []string{
			"Cannot install module with placeholder values in a module bay with no position defined."}})
		return
	}
	s.add(endpoint, obj)
	switch {
	case endpoint == "dcim/devices":
		s.instantiate(obj, "device_type", obj)
	case endpoint == "dcim/modules" && replicate:
		dev := s.find("dcim/devices", refID(obj["device"]))
		s.instantiate(obj, "module_type", dev)
	}
	writeJSON(w, http.StatusCreated, obj)
}

// placeholderWithoutPosition is NetBox 4.6's check on installing module obj.
func (s *Server) placeholderWithoutPosition(obj netbox.Object) bool {
	bay := s.find("dcim/module-bays", refID(obj["module_bay"]))
	if bay == nil || (bay["position"] != nil && bay["position"] != "") {
		return false
	}
	for tmplEP := range templates {
		for _, t := range s.objects[tmplEP] {
			if refID(t["module_type"]) == refID(obj["module_type"]) && strings.Contains(fmt.Sprint(t["name"]), "{module}") {
				return true
			}
		}
	}
	return false
}

func (s *Server) update(w http.ResponseWriter, r *http.Request, endpoint, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj := s.find(endpoint, id)
	if obj == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "No " + endpoint + " matches the given query."})
		return
	}
	if match := r.Header.Get("If-Match"); match != "" && match != fmt.Sprintf(`W/"%v"`, obj["last_updated"]) {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	if s.failing(endpoint) {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "injected failure"})
		return
	}
	body, err := s.readBody(r, endpoint)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": err.Error()})
		return
	}
	if endpoint == "extras/image-attachments" && (body["object_type"] == nil || body["object_id"] == nil) {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "attachment parent is required on partial updates"})
		return
	}
	if err := s.apply(endpoint, obj, body); err != nil {
		writeJSON(w, http.StatusBadRequest, err)
		return
	}
	obj["last_updated"] = time.Now().UTC().Format(time.RFC3339Nano)
	obj["display"] = display(obj)
	writeJSON(w, http.StatusOK, obj)
}

func (s *Server) readBody(r *http.Request, endpoint string) (map[string]any, error) {
	mt, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mt == "multipart/form-data" {
		return s.readForm(r, params["boundary"], endpoint)
	}
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	var body map[string]any
	if err := dec.Decode(&body); err != nil {
		return nil, err
	}
	for _, f := range [...]string{"image", "front_image", "rear_image"} {
		if v, ok := body[f].(string); ok && v != "" {
			return nil, fmt.Errorf("%s: The submitted data was not a file. Check the encoding type on the form", f)
		}
	}
	return body, nil
}

func (s *Server) readForm(r *http.Request, boundary, endpoint string) (map[string]any, error) {
	mr := multipart.NewReader(r.Body, boundary)
	body := map[string]any{}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return body, nil
		}
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(part)
		if err != nil {
			return nil, err
		}
		if part.FileName() != "" {
			name := fmt.Sprintf("/media/%s/%s", endpoint, part.FileName())
			s.files[name] = data
			body[part.FormName()] = s.URL + name
			continue
		}
		v := string(data)
		if _, err := strconv.Atoi(v); err == nil {
			body[part.FormName()] = json.Number(v)
		} else {
			body[part.FormName()] = v
		}
	}
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	data, ok := s.files[r.URL.Path]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(data)
}

// apply sets body's fields on obj, nesting references as NetBox answers them.
func (s *Server) apply(endpoint string, obj, body map[string]any) error {
	m := s.reg.Model(endpoint)
	errs := badRequestError{}
	for k, v := range body {
		var f netbox.Field
		if m != nil {
			f, _ = m.Field(strings.TrimSuffix(strings.TrimSuffix(k, "_id"), "_type"))
		}
		if generic, list := f.IsGeneric(); generic && !list {
			obj[k] = v
			continue
		}
		nv, err := s.nest(endpoint, k, v)
		if err != nil {
			errs[k] = []string{err.Error()}
			continue
		}
		obj[k] = nv
	}
	if m != nil {
		for _, f := range m.Fields {
			if generic, list := f.IsGeneric(); generic && !list && obj[f.Name+"_type"] != nil {
				t := s.byType(fmt.Sprint(obj[f.Name+"_type"]), fmt.Sprint(obj[f.Name+"_id"]))
				if t == nil {
					errs[f.Name] = []string{"Related object not found"}
					continue
				}
				obj[f.Name] = Ref(t)
			}
		}
	}
	if len(errs) > 0 {
		return errs
	}
	return nil
}

func (s *Server) nest(endpoint, field string, v any) (any, error) {
	if field == "custom_fields" {
		cfs, _ := v.(map[string]any)
		return s.nestCustomFields(cfs)
	}
	m := s.reg.Model(endpoint)
	if m == nil {
		return v, nil
	}
	f, ok := m.Field(field)
	if !ok {
		return v, nil
	}
	if generic, list := f.IsGeneric(); generic && list {
		items, _ := v.([]any)
		out := make([]any, 0, len(items))
		for _, it := range items {
			term, _ := it.(map[string]any)
			t := s.byType(fmt.Sprint(term["object_type"]), fmt.Sprint(term["object_id"]))
			if t == nil {
				return nil, fmt.Errorf("no %v %v", term["object_type"], term["object_id"])
			}
			out = append(out, map[string]any{"object_type": term["object_type"], "object_id": term["object_id"], "object": Ref(t)})
		}
		return out, nil
	}
	target, list := f.RefTarget()
	if target == "" || v == nil {
		return v, nil
	}
	if !list {
		return s.nestRef(target, v)
	}
	ids, _ := v.([]any)
	out := make([]any, 0, len(ids))
	for _, id := range ids {
		r, err := s.nestRef(target, id)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *Server) nestCustomFields(cfs map[string]any) (any, error) {
	out := map[string]any{}
	for k, cv := range cfs {
		out[k] = cv
		if ep, ok := s.ObjectCustomFields[k]; ok && cv != nil {
			t := s.find(ep, fmt.Sprint(cv))
			if t == nil {
				return nil, fmt.Errorf("custom field %s: no %s %v", k, ep, cv)
			}
			out[k] = Ref(t)
		}
	}
	return out, nil
}

func (s *Server) nestRef(target string, id any) (any, error) {
	t := s.find(target, fmt.Sprint(id))
	if t == nil {
		return nil, fmt.Errorf("invalid pk %q - object does not exist", fmt.Sprint(id))
	}
	return Ref(t), nil
}

func (s *Server) find(endpoint, id string) netbox.Object {
	for _, o := range s.objects[endpoint] {
		if fmt.Sprint(o["id"]) == id {
			return o
		}
	}
	return nil
}

func (s *Server) byType(ct, id string) netbox.Object {
	m := s.reg.ByContentType(ct)
	if m == nil {
		return nil
	}
	return s.find(m.Endpoint, id)
}

func refID(v any) string {
	if m, ok := v.(map[string]any); ok {
		return fmt.Sprint(m["id"])
	}
	return ""
}

// instantiate copies the templates of parent's type into components of device.
func (s *Server) instantiate(parent netbox.Object, typeField string, device netbox.Object) {
	typeID := refID(parent[typeField])
	for tmplEP, compEP := range templates {
		for _, t := range s.objects[tmplEP] {
			if refID(t[typeField]) != typeID {
				continue
			}
			c := netbox.Object{"name": t["name"], "device": Ref(device)}
			if typeField == "module_type" {
				c["module"] = Ref(parent)
			}
			if t["type"] != nil {
				c["type"] = t["type"]
			}
			s.add(compEP, c)
		}
	}
}
