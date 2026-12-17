package gitlabcli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"github.com/ftarasenko/koc/internal/auth"
	"github.com/ftarasenko/koc/internal/output"
)

func TestHelpDoesNotExposeEnvironmentTokens(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "destination-secret")
	t.Setenv("GITLAB_SRC_TOKEN", "source-secret")
	cmd := NewCommand(&auth.Options{}, &output.Options{})
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"destination-secret", "source-secret"} {
		if strings.Contains(buf.String(), secret) {
			t.Errorf("help exposes %s", secret)
		}
	}
}

func TestEndpointReadsTokenAtRuntime(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "environment", true: "flag"}[explicit], func(t *testing.T) {
			t.Setenv("GITLAB_TOKEN", "old-token")
			expected := "runtime-token"
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Authorization"); got != "Bearer "+expected {
					t.Errorf("Authorization=%q", got)
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			defer s.Close()
			var e endpointFlags
			fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
			e.add(fs, "", "GITLAB_", "destination")
			args := []string{"--gitlab-url", s.URL}
			if explicit {
				args = append(args, "--gitlab-token", "flag-token")
				expected = "flag-token"
			}
			if err := fs.Parse(args); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GITLAB_TOKEN", "runtime-token")
			c, err := e.client(&auth.Options{}, "destination")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Version(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
