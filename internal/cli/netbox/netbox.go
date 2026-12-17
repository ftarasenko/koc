// Package netboxcli is "koc netbox": moving NetBox data between two
// instances. It authenticates against NetBox only, never Keystone.
package netboxcli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/ftarasenko/koc/internal/auth"
	"github.com/ftarasenko/koc/internal/netbox"
	"github.com/ftarasenko/koc/internal/output"
)

const netboxLong = `Work with NetBox data (koc-specific; NetBox is not an OpenStack service).

The destination instance is given by --netbox-url and --netbox-token
(env NETBOX_URL, NETBOX_TOKEN), the source by the --src-netbox-* flags
(env NETBOX_SRC_URL, NETBOX_SRC_TOKEN). Pass tokens through the environment:
a command-line argument is visible in the process list.`

type endpointFlags struct {
	url, token, cacert string
	tokenEnv           string
	tokenFlag          *pflag.Flag
	insecure           bool
	mediaDir           string
}

func (e *endpointFlags) add(fs *pflag.FlagSet, prefix, envPrefix, what string) {
	fs.StringVar(&e.url, prefix+"netbox-url", os.Getenv(envPrefix+"URL"),
		fmt.Sprintf("%s NetBox URL (env %sURL)", what, envPrefix))
	e.tokenEnv = envPrefix + "TOKEN"
	fs.StringVar(&e.token, prefix+"netbox-token", "",
		fmt.Sprintf("%s NetBox API token (env %sTOKEN)", what, envPrefix))
	e.tokenFlag = fs.Lookup(prefix + "netbox-token")
	fs.StringVar(&e.cacert, prefix+"netbox-cacert", os.Getenv(envPrefix+"CACERT"),
		fmt.Sprintf("CA bundle for the %s NetBox (env %sCACERT)", what, envPrefix))
	fs.BoolVar(&e.insecure, "insecure-"+prefix+"netbox", auth.EnvBool(envPrefix+"SKIP_VERIFY"),
		fmt.Sprintf("disable TLS verification for the %s NetBox (env %sSKIP_VERIFY)", what, envPrefix))
}

func (e *endpointFlags) client(a *auth.Options, what string) (*netbox.Client, error) {
	if e.url == "" {
		return nil, fmt.Errorf("%s NetBox URL is required", what)
	}
	token := e.token
	if e.tokenFlag != nil && !e.tokenFlag.Changed {
		token = os.Getenv(e.tokenEnv)
	}
	cfg := netbox.Config{URL: e.url, Token: token, Insecure: e.insecure, Timeout: a.Timeout, Debug: a.Debug, MediaDir: e.mediaDir}
	if e.cacert != "" && !e.insecure {
		pem, err := os.ReadFile(e.cacert)
		if err != nil {
			return nil, fmt.Errorf("reading the %s NetBox CA bundle: %w", what, err)
		}
		cfg.CACertPEM = pem
	}
	c, err := netbox.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("%s netbox: %w", what, err)
	}
	return c, nil
}

// NewCommand builds the "netbox" command group.
func NewCommand(a *auth.Options, o *output.Options) *cobra.Command {
	var src, dst endpointFlags
	cmd := &cobra.Command{
		Use:   "netbox",
		Short: "Move NetBox data between instances (koc-specific)",
		Long:  netboxLong,
	}
	pf := cmd.PersistentFlags()
	dst.add(pf, "", "NETBOX_", "destination")
	src.add(pf, "src-", "NETBOX_SRC_", "source")
	cmd.AddCommand(newMigrateCommand(a, o, &src, &dst))
	return cmd
}
