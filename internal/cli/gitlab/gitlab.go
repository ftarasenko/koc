// Package gitlabcli is "koc gitlab": moving a project between two GitLab
// instances. It authenticates against GitLab only, never Keystone.
package gitlabcli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/ftarasenko/koc/internal/auth"
	"github.com/ftarasenko/koc/internal/gitlab"
	"github.com/ftarasenko/koc/internal/output"
)

const gitlabLong = `Work with GitLab projects (koc-specific; GitLab is not an OpenStack service).

The destination instance is given by --gitlab-url and --gitlab-token
(env GITLAB_URL, GITLAB_TOKEN), the source by the --src-gitlab-* flags
(env GITLAB_SRC_URL, GITLAB_SRC_TOKEN). Pass tokens through the environment:
a command-line argument is visible in the process list.

A token is a personal, project, group or OAuth access token with the api scope.
Creating projects and enabling deploy keys known to the instance need an admin
token on the destination.`

// endpointFlags are the connection settings of one GitLab instance.
type endpointFlags struct {
	url, token, cacert string
	tokenEnv           string
	tokenFlag          *pflag.Flag
	insecure           bool
}

func (e *endpointFlags) add(fs *pflag.FlagSet, prefix, envPrefix, what string) {
	fs.StringVar(&e.url, prefix+"gitlab-url", os.Getenv(envPrefix+"URL"),
		fmt.Sprintf("%s GitLab URL (env %sURL)", what, envPrefix))
	e.tokenEnv = envPrefix + "TOKEN"
	fs.StringVar(&e.token, prefix+"gitlab-token", "",
		fmt.Sprintf("%s GitLab access token (env %sTOKEN)", what, envPrefix))
	e.tokenFlag = fs.Lookup(prefix + "gitlab-token")
	fs.StringVar(&e.cacert, prefix+"gitlab-cacert", os.Getenv(envPrefix+"CACERT"),
		fmt.Sprintf("CA bundle for the %s GitLab (env %sCACERT)", what, envPrefix))
	fs.BoolVar(&e.insecure, "insecure-"+prefix+"gitlab", auth.EnvBool(envPrefix+"SKIP_VERIFY"),
		fmt.Sprintf("disable TLS verification for the %s GitLab (env %sSKIP_VERIFY)", what, envPrefix))
}

func (e *endpointFlags) client(a *auth.Options, what string) (*gitlab.Client, error) {
	if e.url == "" {
		return nil, fmt.Errorf("%s GitLab URL is required", what)
	}
	token := e.token
	if e.tokenFlag != nil && !e.tokenFlag.Changed {
		token = os.Getenv(e.tokenEnv)
	}
	cfg := gitlab.Config{URL: e.url, Token: token, Insecure: e.insecure, Timeout: a.Timeout, Debug: a.Debug}
	if e.cacert != "" && !e.insecure {
		pem, err := os.ReadFile(e.cacert)
		if err != nil {
			return nil, fmt.Errorf("reading the %s GitLab CA bundle: %w", what, err)
		}
		cfg.CACertPEM = pem
	}
	c, err := gitlab.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("%s gitlab: %w", what, err)
	}
	return c, nil
}

// NewCommand builds the "gitlab" command group.
func NewCommand(a *auth.Options, o *output.Options) *cobra.Command {
	var src, dst endpointFlags
	cmd := &cobra.Command{
		Use:   "gitlab",
		Short: "Move GitLab projects between instances (koc-specific)",
		Long:  gitlabLong,
	}
	pf := cmd.PersistentFlags()
	dst.add(pf, "", "GITLAB_", "destination")
	src.add(pf, "src-", "GITLAB_SRC_", "source")

	project := &cobra.Command{Use: "project", Short: "Work with GitLab projects"}
	project.AddCommand(newProjectMigrateCommand(a, o, &src, &dst))
	cmd.AddCommand(project)
	return cmd
}
