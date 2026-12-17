// Package gitlab is a minimal GitLab REST v4 client for moving a project between instances,
// without a vendored SDK; bodies are never logged, as they carry variable values and tokens.
package gitlab

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// ErrNotFound matches a 404 from GitLab.
var ErrNotFound = errors.New("not found")

// APIError is a non-2xx answer other than 404.
type APIError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("gitlab %s %s: HTTP %d", e.Method, trimQuery(e.Path), e.Status)
}

// IsStatus reports whether err is an APIError with the given HTTP status.
func IsStatus(err error, status int) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == status
}

// Config holds the connection settings of one GitLab instance.
type Config struct {
	URL       string // e.g. https://gitlab.example.com
	Token     string // personal, project, group or OAuth access token
	CACertPEM []byte
	Insecure  bool
	// Timeout caps one request; zero or negative leaves the whole exchange uncapped.
	Timeout time.Duration
	Debug   bool
}

// Client talks to one GitLab instance.
type Client struct {
	cfg Config
	hc  *http.Client
	// retryWait is the pause before retrying a 429 that names no Retry-After.
	retryWait time.Duration
}

// New builds a client. It performs no request.
func New(cfg Config) (*Client, error) {
	if cfg.URL == "" {
		return nil, errors.New("gitlab URL is required")
	}
	if cfg.Token == "" {
		return nil, fmt.Errorf("gitlab token is required for %s", cfg.URL)
	}
	cfg.URL = strings.TrimRight(cfg.URL, "/")
	tlsCfg, err := TLSConfig(cfg)
	if err != nil {
		return nil, err
	}
	warnCleartext("the GitLab endpoint", cfg.URL)
	timeout := cfg.Timeout
	if timeout < 0 {
		timeout = 0
	}
	return &Client{cfg: cfg, hc: newHTTPClient(tlsCfg, timeout), retryWait: 2 * time.Second}, nil
}

// TLSConfig is the TLS policy of cfg, shared with the git transport.
func TLSConfig(cfg Config) (*tls.Config, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.Insecure {
		tlsCfg.InsecureSkipVerify = true
		warnInsecure("GitLab at " + cfg.URL)
	} else if len(cfg.CACertPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(cfg.CACertPEM) {
			return nil, fmt.Errorf("no certificates parsed from the CA bundle for %s", cfg.URL)
		}
		tlsCfg.RootCAs = pool
	}
	return tlsCfg, nil
}

// URL is the instance address without a trailing slash.
func (c *Client) URL() string { return c.cfg.URL }

// Config returns the settings the client was built from.
func (c *Client) Config() Config { return c.cfg }

// maxRetries bounds the retries of a rate-limited (429) request.
const maxRetries = 4

// do sends one API request. path is relative to /api/v4; body, when not nil, is
// sent as JSON. It returns the response headers for pagination.
func (c *Client) do(ctx context.Context, method, path string, body any, out any) (http.Header, error) {
	var payload []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = b
	}
	for attempt := 0; ; attempt++ {
		h, status, data, err := c.once(ctx, method, path, payload)
		if err != nil {
			return nil, err
		}
		if status == http.StatusTooManyRequests && attempt < maxRetries {
			if err := sleep(ctx, retryAfter(h, c.retryWait)); err != nil {
				return nil, err
			}
			continue
		}
		if status == http.StatusNotFound {
			return nil, fmt.Errorf("gitlab %s %s: %w", method, trimQuery(path), ErrNotFound)
		}
		if status < 200 || status >= 300 {
			return nil, &APIError{Method: method, Path: trimQuery(path), Status: status, Message: errorMessage(data)}
		}
		if out != nil && len(data) > 0 {
			if err := json.Unmarshal(data, out); err != nil {
				return nil, fmt.Errorf("decoding gitlab %s %s: %w", method, trimQuery(path), err)
			}
		}
		return h, nil
	}
}

func (c *Client) once(ctx context.Context, method, path string, payload []byte) (http.Header, int, []byte, error) {
	var r io.Reader
	if payload != nil {
		r = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.URL+"/api/v4/"+strings.TrimLeft(path, "/"), r)
	if err != nil {
		return nil, 0, nil, safeError("creating GitLab request", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, nil, safeError(fmt.Sprintf("gitlab %s %s: request failed", method, trimQuery(path)), err)
	}
	defer func() { _ = resp.Body.Close() }()
	if c.cfg.Debug {
		fmt.Fprintf(os.Stderr, "gitlab: %s %s -> %d\n", method, trimQuery(path), resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, 0, nil, safeError(fmt.Sprintf("reading gitlab %s %s: failed", method, trimQuery(path)), err)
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

// trimQuery drops the query string from a path for error messages: filters may
// carry user input, never secrets, but the path alone is what identifies the call.
func trimQuery(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		return p[:i]
	}
	return p
}

// errorMessage extracts GitLab's error text: {"message": ...} (string, list or
// field map) or {"error": ...}.
func errorMessage(data []byte) string {
	var e struct {
		Message json.RawMessage `json:"message"`
		Error   string          `json:"error"`
	}
	if json.Unmarshal(data, &e) != nil {
		s := strings.TrimSpace(string(data))
		if len(s) > 200 {
			s = s[:200] + "..."
		}
		return s
	}
	if len(e.Message) > 0 {
		var s string
		if json.Unmarshal(e.Message, &s) == nil {
			return s
		}
		return string(e.Message)
	}
	return e.Error
}

// listAll follows GitLab's offset pagination (X-Next-Page) over path.
func listAll[T any](ctx context.Context, c *Client, path string) ([]T, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	var all []T
	page := "1"
	for page != "" {
		var batch []T
		h, err := c.do(ctx, http.MethodGet, path+sep+"per_page=100&page="+page, nil, &batch)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		page = h.Get("X-Next-Page")
	}
	return all, nil
}

// PathID escapes a full path ("group/sub/project") as a project or namespace ID.
func PathID(fullPath string) string { return url.PathEscape(fullPath) }
