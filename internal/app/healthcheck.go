package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/prometheus/exporter-toolkit/web"
	"gopkg.in/yaml.v3"
)

const defaultHealthcheckTimeout = 5 * time.Second

// healthcheckWebConfig mirrors only the tls_server_config fields of
// exporter-toolkit's web.Config that enable TLS. Unmarshaling web.Config
// directly with yaml.v3 fails because web.Cipher and web.Curve implement
// yaml.v2's UnmarshalYAML interface.
//
//nolint:tagliatelle // matches exporter-toolkit's snake_case YAML schema
type healthcheckWebConfig struct {
	TLSConfig struct {
		TLSCert       string `yaml:"cert"`
		TLSKey        string `yaml:"key"`
		ClientCAsText string `yaml:"client_ca"`
		TLSCertPath   string `yaml:"cert_file"`
		TLSKeyPath    string `yaml:"key_file"`
		ClientAuth    string `yaml:"client_auth_type"`
		ClientCAs     string `yaml:"client_ca_file"`
	} `yaml:"tls_server_config"`
}

// validateHealthcheckTimeout rejects non-positive --healthcheck.timeout values
// on every invocation, so invalid shared flags fail on daemon startup too.
func validateHealthcheckTimeout(timeout time.Duration) error {
	if timeout <= 0 {
		return fmt.Errorf("--healthcheck.timeout must be positive, got %s", timeout)
	}

	return nil
}

// validateHealthcheckFlags rejects flag combinations that --healthcheck cannot
// honor.
func validateHealthcheckFlags(
	scrapeStdout bool,
	webConfig *web.FlagConfig,
	windowsService bool,
) error {
	if windowsService {
		return errors.New("--healthcheck cannot be used when running as a Windows service")
	}

	if scrapeStdout {
		return errors.New("--healthcheck cannot be combined with --scrape.stdout")
	}

	if webConfig.WebSystemdSocket != nil && *webConfig.WebSystemdSocket {
		return errors.New("--healthcheck cannot be combined with --web.systemd-socket")
	}

	if webConfig.WebListenAddresses == nil || len(*webConfig.WebListenAddresses) == 0 {
		return errors.New("--healthcheck requires at least one --web.listen-address")
	}

	return nil
}

// webConfigUsesTLS reports whether the exporter-toolkit web configuration file
// enables TLS.
func webConfigUsesTLS(configPath string) (bool, error) {
	if configPath == "" {
		return false, nil
	}

	raw, err := os.ReadFile(configPath)
	if err != nil {
		return false, fmt.Errorf("failed to read web config file %q: %w", configPath, err)
	}

	var cfg healthcheckWebConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return false, fmt.Errorf("failed to parse web config file %q: %w", configPath, err)
	}

	tlsCfg := cfg.TLSConfig

	return tlsCfg.TLSCertPath != "" ||
		tlsCfg.TLSCert != "" ||
		tlsCfg.TLSKeyPath != "" ||
		tlsCfg.TLSKey != "" ||
		tlsCfg.ClientCAs != "" ||
		tlsCfg.ClientCAsText != "" ||
		tlsCfg.ClientAuth != "", nil
}

// healthcheckTargetURL turns a listen address from --web.listen-address into
// the loopback URL for /-/healthy.
func healthcheckTargetURL(listenAddress, network string, useTLS bool) (string, error) {
	if strings.HasPrefix(listenAddress, "vsock://") {
		return "", fmt.Errorf("unsupported healthcheck listen address %q", listenAddress)
	}

	host, port, err := net.SplitHostPort(listenAddress)
	if err != nil {
		return "", fmt.Errorf("invalid healthcheck listen address %q: %w", listenAddress, err)
	}

	if port == "" {
		return "", fmt.Errorf("invalid healthcheck listen address %q: missing port", listenAddress)
	}

	switch host {
	case "":
		if network == "tcp6" {
			host = "::1"
		} else {
			host = "127.0.0.1"
		}
	case "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}

	scheme := "http"
	if useTLS {
		scheme = "https"
	}

	target := &url.URL{
		Scheme: scheme,
		Host:   net.JoinHostPort(host, port),
		Path:   "/-/healthy",
	}

	return target.String(), nil
}

// newHealthcheckTransport builds a one-shot HTTP transport for the local
// healthcheck probe without proxy interference or connection pooling.
func newHealthcheckTransport(network string, useTLS, insecureSkipVerify bool) *http.Transport {
	var dialer net.Dialer

	transport := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		DialContext: func(dialCtx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(dialCtx, network, addr)
		},
	}

	if useTLS && insecureSkipVerify {
		// Opt-in via --healthcheck.insecure-skip-verify for local probes against
		// self-signed certificates, DNS-only SANs, or the distroless nossl image.
		transport.TLSClientConfig = &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: insecureSkipVerify, //nolint:gosec // opt-in via --healthcheck.insecure-skip-verify
		}
	}

	return transport
}

// runHealthcheck probes /-/healthy on listenAddress and returns nil only when
// the server answers HTTP 200 OK.
func runHealthcheck(
	ctx context.Context,
	listenAddress, webConfigFile, network string,
	timeout time.Duration,
	insecureSkipVerify bool,
) error {
	useTLS, err := webConfigUsesTLS(webConfigFile)
	if err != nil {
		return err
	}

	targetURL, err := healthcheckTargetURL(listenAddress, network, useTLS)
	if err != nil {
		return err
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := &http.Client{
		Transport: newHealthcheckTransport(network, useTLS, insecureSkipVerify),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, targetURL, http.NoBody)
	if err != nil {
		return fmt.Errorf("failed to build healthcheck request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("healthcheck request to %s failed: %w", targetURL, err)
	}

	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck %s returned status %s", targetURL, resp.Status)
	}

	return nil
}
