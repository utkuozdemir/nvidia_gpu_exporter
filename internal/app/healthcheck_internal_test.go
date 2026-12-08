package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/exporter-toolkit/web"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateHealthcheckFlags(t *testing.T) {
	t.Parallel()

	boolPtr := func(val bool) *bool { return &val }
	addrsPtr := func(addrs ...string) *[]string { return &addrs }
	validCfg := &web.FlagConfig{WebListenAddresses: addrsPtr(":9835"), WebSystemdSocket: boolPtr(false)}

	tests := []struct {
		name           string
		scrapeStdout   bool
		webConfig      *web.FlagConfig
		windowsService bool
		wantErr        string
	}{
		{name: "valid defaults"},
		{name: "rejects windows service", windowsService: true, wantErr: "Windows service"},
		{name: "rejects scrape stdout", scrapeStdout: true, wantErr: "--scrape.stdout"},
		{
			name:      "rejects systemd socket",
			webConfig: &web.FlagConfig{WebListenAddresses: addrsPtr(":9835"), WebSystemdSocket: boolPtr(true)},
			wantErr:   "--web.systemd-socket",
		},
		{
			name:      "rejects empty listen addresses",
			webConfig: &web.FlagConfig{WebListenAddresses: addrsPtr()},
			wantErr:   "--web.listen-address",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			cfg := testCase.webConfig
			if cfg == nil {
				cfg = validCfg
			}

			err := validateHealthcheckFlags(
				testCase.scrapeStdout, cfg, testCase.windowsService,
			)
			if testCase.wantErr != "" {
				require.ErrorContains(t, err, testCase.wantErr)

				return
			}

			require.NoError(t, err)
		})
	}
}

func TestValidateHealthcheckTimeout(t *testing.T) {
	t.Parallel()

	for _, timeout := range []time.Duration{0, -time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			t.Parallel()

			err := validateHealthcheckTimeout(timeout)
			require.ErrorContains(t, err, "--healthcheck.timeout must be positive")
		})
	}
}

func TestHealthcheckTargetURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		address   string
		network   string
		useTLS    bool
		want      string
		wantError bool
	}{
		{name: "port only tcp", address: ":9835", network: "tcp", want: "http://127.0.0.1:9835/-/healthy"},
		{name: "port only tcp6", address: ":9835", network: "tcp6", want: "http://[::1]:9835/-/healthy"},
		{name: "ipv4 wildcard", address: "0.0.0.0:9835", network: "tcp", want: "http://127.0.0.1:9835/-/healthy"},
		{name: "ipv6 wildcard", address: "[::]:9835", network: "tcp", want: "http://[::1]:9835/-/healthy"},
		{name: "explicit ipv4", address: "127.0.0.1:9999", network: "tcp", want: "http://127.0.0.1:9999/-/healthy"},
		{name: "explicit ipv6", address: "[::1]:9999", network: "tcp6", want: "http://[::1]:9999/-/healthy"},
		{name: "explicit host", address: "localhost:9835", network: "tcp", want: "http://localhost:9835/-/healthy"},
		{name: "tls https", address: ":9835", network: "tcp", useTLS: true, want: "https://127.0.0.1:9835/-/healthy"},
		{name: "missing port", address: "127.0.0.1", network: "tcp", wantError: true},
		{name: "empty port", address: "127.0.0.1:", network: "tcp", wantError: true},
		{name: "empty address", address: "", network: "tcp", wantError: true},
		{name: "vsock address", address: "vsock://:9835", network: "tcp", wantError: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := healthcheckTargetURL(testCase.address, testCase.network, testCase.useTLS)
			if testCase.wantError {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, testCase.want, got)
		})
	}
}

func TestWebConfigUsesTLSErrors(t *testing.T) {
	t.Parallel()

	t.Run("empty path returns false", func(t *testing.T) {
		t.Parallel()

		usesTLS, err := webConfigUsesTLS("")
		require.NoError(t, err)
		assert.False(t, usesTLS)
	})

	t.Run("missing file returns error", func(t *testing.T) {
		t.Parallel()

		_, err := webConfigUsesTLS(filepath.Join(t.TempDir(), "missing.yaml"))
		require.Error(t, err)
	})

	t.Run("invalid yaml returns error", func(t *testing.T) {
		t.Parallel()

		cfgPath := filepath.Join(t.TempDir(), "web.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("tls_server_config: ["), 0o600))

		_, err := webConfigUsesTLS(cfgPath)
		require.Error(t, err)
	})
}

func TestWebConfigUsesTLS(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{
			name:    "basic auth and http config only",
			content: "http_server_config:\n  http2: true\nbasic_auth_users:\n  prom: $2y$10$hash\n",
			want:    false,
		},
		{
			name:    "tls cert and key files",
			content: "tls_server_config:\n  cert_file: /etc/ssl/cert.pem\n  key_file: /etc/ssl/key.pem\n",
			want:    true,
		},
		{
			name:    "inline tls cert and key with cipher suites",
			content: "tls_server_config:\n  cert: foo\n  key: bar\n  cipher_suites:\n    - TLS_AES_128_GCM_SHA256\n",
			want:    true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			cfgPath := filepath.Join(t.TempDir(), "web.yaml")
			require.NoError(t, os.WriteFile(cfgPath, []byte(testCase.content), 0o600))

			usesTLS, err := webConfigUsesTLS(cfgPath)
			require.NoError(t, err)
			assert.Equal(t, testCase.want, usesTLS)
		})
	}
}

func TestRunHealthcheckStatusAndRedirects(t *testing.T) {
	t.Parallel()

	t.Run("http 200 succeeds", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
			assert.Equal(t, "/-/healthy", req.URL.Path)
			writer.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		require.NoError(t, runHealthcheck(t.Context(), srv.Listener.Addr().String(), "", "tcp",
			defaultHealthcheckTimeout, false))
	})

	t.Run("http 503 fails", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		err := runHealthcheck(t.Context(), srv.Listener.Addr().String(), "", "tcp",
			defaultHealthcheckTimeout, false)
		require.ErrorContains(t, err, "503")
	})

	t.Run("redirect is not followed and fails", func(t *testing.T) {
		t.Parallel()

		target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
			http.Redirect(writer, req, target.URL, http.StatusFound)
		}))
		defer srv.Close()

		err := runHealthcheck(t.Context(), srv.Listener.Addr().String(), "", "tcp",
			defaultHealthcheckTimeout, false)
		require.ErrorContains(t, err, "302")
	})
}

func TestRunHealthcheckTLS(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		assert.Equal(t, "/-/healthy", req.URL.Path)
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	cfgPath := filepath.Join(t.TempDir(), "web.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("tls_server_config:\n  cert_file: dummy\n"), 0o600))

	t.Run("fails verification by default", func(t *testing.T) {
		t.Parallel()

		err := runHealthcheck(t.Context(), srv.Listener.Addr().String(), cfgPath, "tcp",
			defaultHealthcheckTimeout, false)
		require.Error(t, err)
	})

	t.Run("succeeds with insecure skip verify", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, runHealthcheck(t.Context(), srv.Listener.Addr().String(), cfgPath, "tcp",
			defaultHealthcheckTimeout, true))
	})
}

func TestRunHealthcheckNetworkAndTimeout(t *testing.T) {
	t.Parallel()

	t.Run("unreachable listener fails", func(t *testing.T) {
		t.Parallel()

		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)

		addr := listener.Addr().String()
		require.NoError(t, listener.Close())

		err = runHealthcheck(t.Context(), addr, "", "tcp", defaultHealthcheckTimeout, false)
		require.Error(t, err)
	})

	t.Run("cancelled context fails", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err := runHealthcheck(ctx, srv.Listener.Addr().String(), "", "tcp", defaultHealthcheckTimeout, false)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("slow server hits probe timeout", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
			<-req.Context().Done()
		}))
		defer srv.Close()

		err := runHealthcheck(t.Context(), srv.Listener.Addr().String(), "", "tcp", 50*time.Millisecond, false)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestRunHealthcheckEndToEnd(t *testing.T) {
	t.Parallel()

	t.Run("plain http server with wildcard port and skipped daemon flags", func(t *testing.T) {
		t.Parallel()

		addr := startDemoExporterForHealthcheck(t, nil)
		_, port, err := net.SplitHostPort(addr)
		require.NoError(t, err)

		err = Run(t.Context(), []string{
			"--log.level=error",
			"--web.listen-address=:" + port,
			"--web.telemetry-path=/-/healthy",
			"--collect.backend=exec",
			"--nvidia-smi-command=/nonexistent",
			"--collect.interval=15s",
			"--healthcheck.timeout=2s",
			"--healthcheck",
		}, Options{
			OnListen: func([]net.Addr) { t.Error("OnListen must not be called in --healthcheck mode") },
		})
		require.NoError(t, err)
	})

	t.Run("https server with self-signed cert", func(t *testing.T) {
		t.Parallel()

		cfgPath := writeSelfSignedWebConfig(t)
		addr := startDemoExporterForHealthcheck(t, []string{"--web.config.file=" + cfgPath})

		err := Run(t.Context(), []string{
			"--log.level=error",
			"--web.listen-address=" + addr,
			"--web.config.file=" + cfgPath,
			"--healthcheck",
		}, Options{})
		require.Error(t, err)

		err = Run(t.Context(), []string{
			"--log.level=error",
			"--web.listen-address=" + addr,
			"--web.config.file=" + cfgPath,
			"--healthcheck.insecure-skip-verify",
			"--healthcheck",
		}, Options{})
		require.NoError(t, err)
	})
}

func TestRunHealthcheckEndToEndValidation(t *testing.T) {
	t.Parallel()

	t.Run("rejects conflicting flags", func(t *testing.T) {
		t.Parallel()

		err := Run(t.Context(), []string{
			"--log.level=error",
			"--scrape.stdout",
			"--healthcheck",
		}, Options{})
		require.ErrorContains(t, err, "--healthcheck cannot be combined with --scrape.stdout")

		err = Run(t.Context(), []string{
			"--log.level=error",
			"--healthcheck",
		}, Options{WindowsService: true})
		require.ErrorContains(t, err, "--healthcheck cannot be used when running as a Windows service")
	})

	t.Run("rejects non-positive timeout with or without healthcheck", func(t *testing.T) {
		t.Parallel()

		err := Run(t.Context(), []string{
			"--log.level=error",
			"--healthcheck.timeout=0s",
			"--healthcheck",
		}, Options{})
		require.ErrorContains(t, err, "--healthcheck.timeout must be positive")

		err = Run(t.Context(), []string{
			"--log.level=error",
			"--collect.backend=demo",
			"--healthcheck.timeout=0s",
		}, Options{})
		require.ErrorContains(t, err, "--healthcheck.timeout must be positive")
	})
}

func startDemoExporterForHealthcheck(t *testing.T, extraArgs []string) string {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	listenCh := make(chan []net.Addr, 1)
	doneCh := make(chan error, 1)

	args := append([]string{
		"--log.level=error",
		"--collect.backend=demo",
		"--web.listen-address=127.0.0.1:0",
	}, extraArgs...)

	go func() {
		doneCh <- Run(ctx, args, Options{
			OnListen: func(addrs []net.Addr) { listenCh <- addrs },
		})
	}()

	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-doneCh)
	})

	select {
	case addrs := <-listenCh:
		require.Len(t, addrs, 1)

		return addrs[0].String()
	case err := <-doneCh:
		doneCh <- err

		t.Fatalf("exporter exited before listening: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for exporter to listen")
	}

	return ""
}

func writeSelfSignedWebConfig(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(time.Hour),
		DNSNames:     []string{"localhost"},
	}

	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	cfgPath := filepath.Join(dir, "web.yaml")

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	require.NoError(t, os.WriteFile(certPath, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyPath, keyPEM, 0o600))

	cfg := "tls_server_config:\n  cert_file: " + certPath + "\n  key_file: " + keyPath + "\n"
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))

	return cfgPath
}
