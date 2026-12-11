package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

type errorTransport struct{ err error }

func (t errorTransport) RoundTrip(_ *http.Request) (*http.Response, error) { return nil, t.err }

func TestAPIErrorsDoNotEchoServerSecrets(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"message":"server-secret https://user:password@example.com/object?signature=signed-secret"}`)
	})
	_, err := c.Version(context.Background())
	assertSafeError(t, err)
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusBadRequest || !strings.Contains(ae.Message, "server-secret") {
		t.Fatalf("API error diagnostics missing: %#v", ae)
	}
}

func TestLFSErrorsDoNotEchoServerSecrets(t *testing.T) {
	for _, phase := range []string{"batch", "object", "transfer"} {
		t.Run(phase, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if phase == "object" {
					_, _ = fmt.Fprint(w, `{"objects":[{"oid":"oid","size":1,"error":{"code":403,"message":"server-secret"}}]}`)
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, "server-secret https://user:password@example.com/object?signature=signed-secret")
			})
			var err error
			switch phase {
			case "batch":
				_, err = c.lfsBatch(context.Background(), c.URL()+"/repo.git", "download", []LFSObject{{OID: "oid", Size: 1}})
			case "object":
				_, err = MissingLFS(context.Background(), c, c.URL()+"/repo.git", []LFSObject{{OID: "oid", Size: 1}})
			case "transfer":
				resp, transferErr := c.lfsTransfer(context.Background(), http.MethodGet, lfsAction{Href: c.URL() + "/object?signature=signed-secret"}, nil, 0)
				if resp != nil {
					_ = resp.Body.Close()
				}
				err = transferErr
			}
			assertSafeError(t, err)
		})
	}
}

func TestTransportErrorsAreSafeAndUnwrap(t *testing.T) {
	for _, phase := range []string{"api", "batch", "transfer"} {
		t.Run(phase, func(t *testing.T) {
			cause := fmt.Errorf("server-secret: %w", context.Canceled)
			transportErr := &url.Error{Op: "Get", URL: "https://user:password@example.com/object?signature=signed-secret", Err: cause}
			c, err := New(Config{URL: "https://example.com", Token: "tok"})
			if err != nil {
				t.Fatal(err)
			}
			c.hc.Transport = errorTransport{err: transportErr}
			switch phase {
			case "api":
				_, err = c.Version(context.Background())
			case "batch":
				_, err = c.lfsBatch(context.Background(), c.URL()+"/repo.git", "download", []LFSObject{{OID: "oid", Size: 1}})
			case "transfer":
				resp, transferErr := c.lfsTransfer(context.Background(), http.MethodGet, lfsAction{Href: "https://user:password@example.com/object?signature=signed-secret"}, nil, 0)
				if resp != nil {
					_ = resp.Body.Close()
				}
				err = transferErr
			}
			assertSafeError(t, err)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation cause lost: %v", err)
			}
			var ue *url.Error
			if !errors.As(err, &ue) {
				t.Fatalf("URL cause lost: %v", err)
			}
		})
	}
}

func TestMalformedLFSActionURLIsSafe(t *testing.T) {
	c, err := New(Config{URL: "https://example.com", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	resp, transferErr := c.lfsTransfer(context.Background(), http.MethodGet, lfsAction{Href: "https://user:password@example.com/%zz?signature=signed-secret"}, nil, 0)
	if resp != nil {
		_ = resp.Body.Close()
	}
	err = transferErr
	assertSafeError(t, err)
}

func assertSafeError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, secret := range []string{"server-secret", "signed-secret", "password", "signature="} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error exposes %q: %v", secret, err)
		}
	}
}

func TestCopyLFSDoesNotEchoObjectErrors(t *testing.T) {
	for _, sourceFailure := range []bool{false, true} {
		t.Run(fmt.Sprint(sourceFailure), func(t *testing.T) {
			source := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if sourceFailure {
					_, _ = fmt.Fprint(w, `{"objects":[{"oid":"oid","size":1,"error":{"code":403,"message":"server-secret"}}]}`)
				} else {
					_, _ = fmt.Fprint(w, `{"objects":[{"oid":"oid","size":1}]}`)
				}
			})
			dest := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, `{"objects":[{"oid":"oid","size":1,"error":{"code":403,"message":"server-secret"}}]}`)
			})
			err := CopyLFS(context.Background(), source, dest, source.URL()+"/repo.git", dest.URL()+"/repo.git", []LFSObject{{OID: "oid", Size: 1}}, t.TempDir())
			assertSafeError(t, err)
		})
	}
}
