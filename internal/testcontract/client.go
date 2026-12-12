// Package testcontract provides isolated HTTP fixtures for service contract tests.
package testcontract

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Client talks to a fake or an explicitly configured real service.
type Client struct {
	URL, Token     string
	Header, Scheme string
	HTTP           *http.Client
}

// New selects an opt-in real endpoint; fake mode remains fully offline.
func New(t testing.TB, prefix, url, token, header, scheme string) *Client {
	t.Helper()
	if live := os.Getenv(prefix + "_URL"); live != "" {
		url = live
		token = os.Getenv(prefix + "_TOKEN")
		if token == "" {
			t.Fatal(prefix + "_TOKEN is required with _URL")
		}
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if os.Getenv(prefix+"_INSECURE") == "true" {
		tlsConfig.InsecureSkipVerify = true
	}
	return &Client{URL: strings.TrimRight(url, "/"), Token: token, Header: header, Scheme: scheme, HTTP: &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{TLSClientConfig: tlsConfig}}}
}

// Request checks the status and returns a decoded response without logging credentials or bodies.
func (c *Client) Request(t testing.TB, method, path string, body any, want int) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(c.Header, c.Scheme+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatalf("contract %s %s: request failed: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != want {
		t.Fatalf("contract %s %s: status %d, want %d", method, path, resp.StatusCode, want)
	}
	if want == http.StatusNoContent || want == http.StatusAccepted {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	var out map[string]any
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("contract %s %s: invalid JSON", method, path)
	}
	return out
}

// Name returns a fixture name unique to this invocation.
func Name() string { return "koc-contract-" + strconv.FormatInt(time.Now().UnixNano(), 36) }

// ID returns a numeric identifier from a response.
func ID(v any) string { return fmt.Sprint(v) }

// Create registers fixture cleanup before callers inspect the response.
func (c *Client) Create(t testing.TB, collection string, body any, deleteStatus int) map[string]any {
	t.Helper()
	object := c.Request(t, http.MethodPost, collection, body, http.StatusCreated)
	path := strings.TrimRight(collection, "/") + "/" + ID(object["id"])
	if strings.HasSuffix(collection, "/") {
		path += "/"
	}
	t.Cleanup(func() { c.Request(t, http.MethodDelete, path, nil, deleteStatus) })
	return object
}
