// Package netbox is a minimal NetBox REST client and the model registry for moving
// data between NetBox instances; bodies are never logged, as they may carry secrets.
package netbox

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrNotFound matches a 404 from NetBox.
var ErrNotFound = errors.New("not found")

// APIError is a non-2xx answer other than 404.
type APIError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("netbox %s %s: HTTP %d", e.Method, trimQuery(e.Path), e.Status)
}

var validationField = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
var sensitiveValidation = regexp.MustCompile(`(?i)(token|secret|password|credential|private.key|authorization|bearer|://|signature|api.key|[a-zA-Z0-9_+/=-]{32,})`)

// secretName marks fields that hold a secret; secretText also marks free-form
// fields that can carry one. An endpoint with a secretName field hides all its text.
var (
	secretName = regexp.MustCompile(`(?i)(psk|key|secret|password|passphrase|token|community|credential)`)
	secretText = regexp.MustCompile(`(?i)(local_context_data|template_code|^data$)`)
)

// secretBearing reports whether an endpoint's rejection text must stay hidden:
// it has a secret field, or it stores free-form text that can hold one.
func secretBearing(m *Model) bool {
	if m == nil {
		return false
	}
	switch m.Endpoint {
	case "extras/config-contexts", "extras/config-templates", "extras/export-templates":
		return true
	}
	return slices.ContainsFunc(m.Fields, func(f Field) bool { return secretName.MatchString(f.Name) || secretText.MatchString(f.Name) })
}

// writeFailure explains a rejected write. For an endpoint that carries
// secrets, and for a secret field anywhere, only field names and the status
// are shown: NetBox's text may echo the value, in a field or a general message.
func writeFailure(m *Model, err error) string {
	var api *APIError
	if !errors.As(err, &api) || api.Status != http.StatusBadRequest {
		return err.Error()
	}
	var fields map[string]any
	if json.Unmarshal([]byte(api.Message), &fields) != nil {
		return err.Error()
	}
	hideText := secretBearing(m)
	var details, names []string
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		if !validationField.MatchString(field) || len(field) >= 32 {
			continue
		}
		if hideText || secretName.MatchString(field) || secretText.MatchString(field) {
			names = append(names, field)
			continue
		}
		if sensitiveValidation.MatchString(field) {
			continue
		}
		messages, _ := fields[field].([]any)
		for _, raw := range messages {
			msg, ok := raw.(string)
			if !ok || len(msg) > 240 || sensitiveValidation.MatchString(msg) || strings.ContainsAny(msg, "\r\n\t\x1b") {
				continue
			}
			details = append(details, field+": "+msg)
			if len(details) == 3 {
				break
			}
		}
		if len(details) == 3 {
			break
		}
	}
	if len(names) > 0 {
		details = append(details, "rejected fields: "+strings.Join(names, ", "))
	}
	if len(details) == 0 {
		return err.Error()
	}
	return err.Error() + ": " + strings.Join(details, "; ")
}

type requestError struct {
	message string
	cause   error
}

func (e *requestError) Error() string { return e.message }
func (e *requestError) Unwrap() error { return e.cause }

// Config holds the connection settings of one NetBox instance.
type Config struct {
	URL       string // e.g. https://netbox.example.com
	Token     string
	CACertPEM []byte
	Insecure  bool
	// Timeout caps one request; zero disables the exchange deadline.
	Timeout time.Duration
	Debug   bool
	// MediaDir, when set, is a copy of the instance's media directory that
	// Download reads instead of the web server, which serves media only to a
	// signed-in session.
	MediaDir string
}

// Client talks to one NetBox instance.
type Client struct {
	cfg       Config
	hc        *http.Client
	retryWait time.Duration
}

// New builds a client. It performs no request.
func New(cfg Config) (*Client, error) {
	if cfg.URL == "" {
		return nil, errors.New("netbox URL is required")
	}
	if cfg.Token == "" {
		return nil, fmt.Errorf("netbox token is required for %s", cfg.URL)
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.Insecure {
		tlsCfg.InsecureSkipVerify = true
		warnInsecure("NetBox at " + cfg.URL)
	} else if len(cfg.CACertPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(cfg.CACertPEM) {
			return nil, fmt.Errorf("no certificates parsed from the CA bundle for %s", cfg.URL)
		}
		tlsCfg.RootCAs = pool
	}
	warnCleartext("the NetBox endpoint", cfg.URL)
	timeout := cfg.Timeout
	switch {
	case timeout < 0:
		timeout = 0
	}
	return &Client{cfg: cfg, hc: newHTTPClient(tlsCfg, timeout), retryWait: 2 * time.Second}, nil
}

// URL is the instance address without a trailing slash.
func (c *Client) URL() string { return c.cfg.URL }

// authorization picks the scheme by token format: NetBox 4.5 added v2 tokens
// ("nbt_" prefix, Bearer); v1 tokens keep the Token scheme.
func (c *Client) authorization() string {
	if strings.HasPrefix(c.cfg.Token, "nbt_") {
		return "Bearer " + c.cfg.Token
	}
	return "Token " + c.cfg.Token
}

const maxRetries = 4

// do sends one request to path, relative to /api/. The answer is decoded with
// json.Number so IDs and decimals survive unchanged.
func (c *Client) do(ctx context.Context, method, path string, body, out any, responseHeaders ...*http.Header) error {
	var payload []byte
	contentType := "application/json"
	switch b := body.(type) {
	case nil:
	case rawBody:
		payload, contentType = b.data, b.contentType
	default:
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = data
	}
	for attempt := 0; ; attempt++ {
		h, status, data, err := c.once(ctx, method, path, payload, contentType)
		if err != nil {
			return err
		}
		if status == http.StatusTooManyRequests && attempt < maxRetries {
			if err := sleep(ctx, retryAfter(h, c.retryWait)); err != nil {
				return err
			}
			continue
		}
		if status == http.StatusNotFound {
			return fmt.Errorf("netbox %s %s: %w", method, trimQuery(path), ErrNotFound)
		}
		if status < 200 || status >= 300 {
			return &APIError{Method: method, Path: trimQuery(path), Status: status, Message: errorMessage(data)}
		}
		if len(responseHeaders) > 0 {
			*responseHeaders[0] = h
		}
		if out == nil || len(data) == 0 {
			return nil
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if err := dec.Decode(out); err != nil {
			return fmt.Errorf("decoding netbox %s %s: %w", method, trimQuery(path), err)
		}
		return nil
	}
}

// rawBody is a request body sent as is, such as a multipart form.
type rawBody struct {
	data        []byte
	contentType string
}

func (c *Client) once(ctx context.Context, method, path string, payload []byte, contentType string) (http.Header, int, []byte, error) {
	var r io.Reader
	if payload != nil {
		r = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.URL+"/api/"+strings.TrimLeft(path, "/"), r)
	if err != nil {
		return nil, 0, nil, &requestError{message: fmt.Sprintf("netbox %s %s: invalid request URL", method, trimQuery(path)), cause: err}
	}
	if etag, ok := ctx.Value(ifMatchKey{}).(string); ok && method == http.MethodPatch {
		req.Header.Set("If-Match", etag)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", c.authorization())
	if payload != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, nil, &requestError{message: fmt.Sprintf("netbox %s %s: request failed", method, trimQuery(path)), cause: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if c.cfg.Debug {
		fmt.Fprintf(os.Stderr, "netbox: %s %s -> %d\n", method, trimQuery(path), resp.StatusCode)
	}
	data, err := readBounded(resp.Body, 256<<20)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("reading netbox %s %s: %w", method, trimQuery(path), err)
	}
	return resp.Header, resp.StatusCode, data, nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func retryAfter(h http.Header, def time.Duration) time.Duration {
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s >= 0 && s <= 300 {
		return time.Duration(s) * time.Second
	}
	return def
}

func trimQuery(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		return p[:i]
	}
	return p
}

// errorMessage extracts NetBox's {"detail": ...} or a field error map.
func errorMessage(data []byte) string {
	var e struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal(data, &e) == nil && e.Detail != "" {
		return e.Detail
	}
	s := strings.TrimSpace(string(data))
	if len(s) > 4096 {
		return ""
	}
	return s
}

// Status is the part of /api/status/ the migration reads.
type Status struct {
	Version string         `json:"netbox-version"`
	Plugins map[string]any `json:"plugins"`
}

// Status reads /api/status/.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	var s Status
	if err := c.do(ctx, http.MethodGet, "status/", nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// UserID is the id of the user the token belongs to.
func (c *Client) UserID(ctx context.Context) (string, error) {
	var u struct {
		ID json.Number `json:"id"`
	}
	if err := c.do(ctx, http.MethodGet, "authentication-check/", nil, &u); err != nil {
		return "", err
	}
	return u.ID.String(), nil
}

// Endpoints lists "<app>/<endpoint>" for every app under /api/ except status
// and schema; a plugin with an API is listed as "plugins/<plugin>".
func (c *Client) Endpoints(ctx context.Context) ([]string, error) {
	var apps map[string]string
	if err := c.do(ctx, http.MethodGet, "", nil, &apps); err != nil {
		return nil, err
	}
	var out []string
	for app := range apps {
		if app == "status" || app == "schema" {
			continue
		}
		var eps map[string]string
		if err := c.do(ctx, http.MethodGet, app+"/", nil, &eps); err != nil {
			return nil, fmt.Errorf("listing /api/%s/: %w", app, err)
		}
		for ep := range eps {
			out = append(out, app+"/"+ep)
		}
	}
	return out, nil
}

// Object is one NetBox object as the API returns it.
type Object = map[string]any

// pageSize is NetBox's default MAX_PAGE_SIZE; a smaller server limit only means more pages.
const pageSize = 1000

// List reads every object of endpoint ("dcim/devices"); query is extra filter
// parameters without a leading "?".
func (c *Client) List(ctx context.Context, endpoint, query string) ([]Object, error) {
	var all []Object
	for offset := 0; ; {
		var page struct {
			Count   int      `json:"count"`
			Next    *string  `json:"next"`
			Results []Object `json:"results"`
		}
		path := fmt.Sprintf("%s/?limit=%d&offset=%d", endpoint, pageSize, offset)
		if query != "" {
			path += "&" + query
		}
		if err := c.do(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Results...)
		if page.Next == nil || len(page.Results) == 0 {
			return all, nil
		}
		offset += len(page.Results)
	}
}

// Count reads how many objects endpoint holds, without reading them.
func (c *Client) Count(ctx context.Context, endpoint string) (int, error) {
	var page struct {
		Count int `json:"count"`
	}
	if err := c.do(ctx, http.MethodGet, endpoint+"/?limit=1&brief=1", nil, &page); err != nil {
		return 0, err
	}
	return page.Count, nil
}

// Read lists every endpoint reg moves and counts each endpoint's objects;
// skipped endpoints are only counted, so their objects (tokens) are never read.
func Read(ctx context.Context, c *Client, reg *Registry) (Snapshot, map[string]int, error) {
	snap := Snapshot{}
	counts := map[string]int{}
	for _, m := range reg.Models {
		if m.Skip != "" {
			n, err := c.Count(ctx, m.Endpoint)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return nil, nil, fmt.Errorf("counting %s: %w", m.Endpoint, err)
			}
			counts[m.Endpoint] = n
			continue
		}
		objs, err := c.List(ctx, m.Endpoint, m.Query)
		if err != nil {
			return nil, nil, fmt.Errorf("reading %s: %w", m.Endpoint, err)
		}
		for _, o := range objs {
			c.readObjectMedia(ctx, m, o)
		}
		snap[m.Endpoint] = objs
		counts[m.Endpoint] = len(objs)
	}
	return snap, counts, nil
}

// Create posts one object to endpoint and returns it as stored.
func (c *Client) Create(ctx context.Context, endpoint string, body map[string]any) (Object, error) {
	var out Object
	if err := c.do(ctx, http.MethodPost, endpoint+"/", body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Update patches the given fields of object id and returns it as stored.
func (c *Client) Update(ctx context.Context, endpoint, id string, body map[string]any) (Object, error) {
	body, err := c.attachmentParent(ctx, endpoint, id, body)
	if err != nil {
		return nil, err
	}
	var out Object
	if err := c.do(ctx, http.MethodPatch, endpoint+"/"+id+"/", body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type ifMatchKey struct{}

func (c *Client) unchangedContext(ctx context.Context, endpoint string, expected Object) (context.Context, error) {
	var current Object
	var headers http.Header
	if err := c.do(ctx, http.MethodGet, endpoint+"/"+idString(expected["id"])+"/", nil, &current, &headers); err != nil {
		return nil, err
	}
	etag := headers.Get("ETag")
	if etag == "" {
		return nil, errors.New("destination does not provide ETag concurrency protection; update refused")
	}
	previous, ok := expected["last_updated"].(string)
	if !ok || previous == "" || previous != current["last_updated"] {
		return nil, errors.New("destination changed since it was read; update refused")
	}
	return context.WithValue(ctx, ifMatchKey{}, etag), nil
}

// File is an uploaded file's name and content.
type File struct {
	Name string
	Data []byte
}

// CreateImageAttachment uploads an image attachment as NetBox's API takes it: a multipart form.
func (c *Client) CreateImageAttachment(ctx context.Context, fields map[string]string, filename string, image []byte) (Object, error) {
	return c.form(ctx, http.MethodPost, "extras/image-attachments/", fields, map[string]File{"image": {filename, image}})
}

// UploadFiles sets file fields of object id, such as a device type's front_image.
func (c *Client) UploadFiles(ctx context.Context, endpoint, id string, files map[string]File) (Object, error) {
	parent, err := c.attachmentParent(ctx, endpoint, id, nil)
	if err != nil {
		return nil, err
	}
	fields := map[string]string{}
	for k, v := range parent {
		fields[k] = fmt.Sprint(v)
	}
	return c.form(ctx, http.MethodPatch, endpoint+"/"+id+"/", fields, files)
}

func (c *Client) attachmentParent(ctx context.Context, endpoint, id string, body Object) (Object, error) {
	if endpoint != "extras/image-attachments" || body["object_type"] != nil && body["object_id"] != nil {
		return body, nil
	}
	// NetBox 4.3 validates attachment parents even on partial updates.
	var current Object
	if err := c.do(ctx, http.MethodGet, endpoint+"/"+id+"/", nil, &current); err != nil {
		return nil, err
	}
	fields := Object{"object_type": current["object_type"], "object_id": current["object_id"]}
	maps.Copy(fields, body)
	return fields, nil
}

func (c *Client) form(ctx context.Context, method, apiPath string, fields map[string]string, files map[string]File) (Object, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if err := mw.WriteField(k, fields[k]); err != nil {
			return nil, err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(files)) {
		fw, err := mw.CreateFormFile(k, files[k].Name)
		if err != nil {
			return nil, err
		}
		if _, err := fw.Write(files[k].Data); err != nil {
			return nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	var out Object
	if err := c.do(ctx, method, apiPath, rawBody{buf.Bytes(), mw.FormDataContentType()}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Download reads a file NetBox serves, such as an image attachment. The token
// goes only to this instance's own host.
func (c *Client) Download(ctx context.Context, rawURL string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, &requestError{message: "downloading media: invalid URL", cause: err}
	}
	base, _ := url.Parse(c.cfg.URL)
	if !u.IsAbs() {
		u = base.ResolveReference(u)
	}
	if c.cfg.MediaDir != "" {
		return c.readMedia(u.Path)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, &requestError{message: "downloading media: invalid URL", cause: err}
	}
	if u.Host == base.Host && u.Scheme == base.Scheme {
		req.Header.Set("Authorization", c.authorization())
	}
	hc := *c.hc
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		return nil, &requestError{message: "downloading media: request failed", cause: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, errors.New("downloading media: redirected; NetBox serves media to a signed-in session only, not to an API token; give a copy of its media directory instead")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading %s: HTTP %d", u.Path, resp.StatusCode)
	}
	return readBounded(resp.Body, 256<<20)
}

// readMedia reads the file at the media URL path p from MediaDir. Everything
// after the first "/media/" is the file's place under the directory.
func (c *Client) readMedia(p string) ([]byte, error) {
	_, rel, ok := strings.Cut(p, "/media/")
	if !ok {
		return nil, fmt.Errorf("%s is not a media path", p)
	}
	root, err := os.OpenRoot(c.cfg.MediaDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return readBounded(file, 256<<20)
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return data, nil
}
