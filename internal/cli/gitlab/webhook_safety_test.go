package gitlabcli

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab"
)

func TestWebhookReportOmitsDestinationURL(t *testing.T) {
	src, p := seedSource(t)
	p.Hooks = []gitlab.Hook{{ID: 17, URL: "https://user:password@hooks.example.com/secret-path?signature=secret-query"}}
	c := client(t, src)
	project, err := c.Project(t.Context(), p.FullPath())
	if err != nil {
		t.Fatal(err)
	}
	m := migration{env: migrateEnv{src: c}, srcProj: project}
	m.reportNotCopied(t.Context())
	out := fmt.Sprint(m.rows)
	for _, sensitive := range []string{"password", "hooks.example.com", "secret-path", "secret-query"} {
		if strings.Contains(out, sensitive) {
			t.Fatal("webhook URL exposed")
		}
	}
	if !strings.Contains(out, "#17") {
		t.Fatal("webhook identity missing")
	}
}
