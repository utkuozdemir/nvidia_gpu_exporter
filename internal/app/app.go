// Package app wires up and runs the exporter: flag parsing, collection setup,
// metric registration and the HTTP server. It is the single entry behind the
// command-line binary and the in-process integration tests.
package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/alecthomas/kingpin/v2"
	"github.com/coreos/go-systemd/v22/activation"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	clientversion "github.com/prometheus/client_golang/prometheus/collectors/version"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/promslog"
	"github.com/prometheus/common/promslog/flag"
	"github.com/prometheus/common/version"
	"github.com/prometheus/exporter-toolkit/web"
	webflag "github.com/prometheus/exporter-toolkit/web/kingpinflag"
	"golang.org/x/sync/errgroup"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/demo"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/demodata"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/exporter"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/fakesmi"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvidiasmi"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvmlnative"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/slurm"
)

const appName = "nvidia_gpu_exporter"

// scrapeTimeoutHeader is set by Prometheus on every scrape to advertise the
// timeout it applies to it.
const scrapeTimeoutHeader = "X-Prometheus-Scrape-Timeout-Seconds"

// maxScrapeTimeoutSeconds caps the advertised scrape timeout the exporter
// honors. Values beyond it are nonsensical (and would overflow the duration
// conversion), so they are treated like a missing header.
const maxScrapeTimeoutSeconds = 24 * 60 * 60

// xidWatcherExitGrace is how long shutdown waits for the XID watcher's
// bounded driver call to return before abandoning the goroutine.
const xidWatcherExitGrace = 3 * time.Second

// Options carries what the callers inject into a run beyond the command-line
// arguments.
type Options struct {
	// ExtraLogHandler mirrors log records into an additional sink. The
	// Windows service uses it to tee logs into the Windows event log.
	ExtraLogHandler slog.Handler
	// SetDefaultLogger installs the configured logger as the process-wide
	// default. The binary sets this; in-process test runs leave it off so
	// concurrent runs do not race on global state.
	SetDefaultLogger bool
	// OnListen, when set, is called with the bound listener addresses right
	// before serving starts. Tests use it to discover the ephemeral port.
	OnListen func([]net.Addr)
	// Terminate overrides what --help and --version do after printing: the
	// flag parser terminates the process by default, which is exactly what
	// the binary wants, but would kill the whole test process for in-process
	// callers that pass such flags through.
	Terminate func(int)
	// UsageWriter, when set, receives the output of --help and --version
	// instead of os.Stderr.
	UsageWriter io.Writer
	// Stdout, when set, receives the metrics written by --scrape.stdout
	// instead of os.Stdout.
	Stdout io.Writer
	// WindowsService reports whether the process was started by the Windows
	// service control manager.
	WindowsService bool
}

// Run wires up the exporter from the given command-line arguments and serves
// metrics until ctx is cancelled, writes one scrape to stdout and returns when
// --scrape.stdout is set, or probes /-/healthy and returns when --healthcheck is
// set.
//
//nolint:funlen,cyclop,maintidx
func Run(ctx context.Context, args []string, opts Options) error {
	app := kingpin.New(appName, "")

	var (
		webConfig = webflag.AddFlags(app, ":9835")
		network   = app.Flag("web.network",
			"Network type. Valid values are tcp4, tcp6 or tcp (for listening on both stacks).").
			Default("tcp").String()
		readTimeout = app.Flag("web.read-timeout",
			"Maximum duration before timing out read of the request.").
			Default("10s").Duration()
		readHeaderTimeout = app.Flag("web.read-header-timeout",
			"Maximum duration before timing out read of the request headers.").
			Default("10s").Duration()
		writeTimeout = app.Flag("web.write-timeout",
			"Maximum duration before timing out write of the response.").
			Default("15s").Duration()
		idleTimeout = app.Flag("web.idle-timeout",
			"Maximum amount of time to wait for the next request when keep-alive is enabled.").
			Default("60s").Duration()
		metricsPath = app.Flag("web.telemetry-path", "Path under which to expose metrics.").
				Default("/metrics").String()
		maxRequests = app.Flag("web.max-requests",
			"Maximum number of concurrent scrapes of the metrics endpoint. Requests beyond "+
				"the limit are answered with a 503 immediately instead of queueing up behind "+
				"a slow collection. 0 disables the limit.").
			Default("40").Int()
		timeoutOffset = app.Flag("web.timeout-offset",
			"Offset subtracted from the scrape timeout Prometheus advertises in the "+
				scrapeTimeoutHeader+" header, leaving time for the response to reach "+
				"Prometheus. The advertised timeout minus this offset bounds each scrape's "+
				"collection, on top of --collect.timeout.").
			Default("500ms").Duration()
		nvidiaSmiCommand = app.Flag("nvidia-smi-command",
			"Path or command to be used for the nvidia-smi executable. "+
				"Multiple words run the first as the executable with the rest as its arguments "+
				"(e.g. `sudo nvidia-smi` or an ssh wrapper). A path containing spaces must be "+
				"quoted, and the quotes must be part of this value itself, not consumed by the "+
				"shell you set the flag from: --nvidia-smi-command '\"C:\\Program Files\\...\\nvidia-smi.exe\"'.").
			Default(nvidiasmi.DefaultCommand).String()
		qFields = app.Flag("query-field-names",
			fmt.Sprintf("Comma-separated list of the query fields. "+
				"You can find out possible fields by running `nvidia-smi --help-query-gpu`. "+
				"The value `%s` will automatically detect the fields to query.", nvidiasmi.DefaultQField)).
			Default(nvidiasmi.DefaultQField).String()
		qFieldsExclude = app.Flag("query-field-names-exclude",
			"Comma-separated list of query fields to exclude from being queried. "+
				"Names match literally, with `*` as a wildcard for any sequence of characters "+
				"(for example `remapped_rows.histogram.*`). Useful to drop fields that are slow "+
				"or unsupported on a given setup.").
			Default("").String()
		collectBackend = app.Flag("collect.backend",
			"How to collect GPU metrics. `nvml` reads the driver library "+
				"(libnvidia-ml.so.1 on Linux, nvml.dll on Windows) directly without nvidia-smi, "+
				"exposing the core metrics plus NVML-only extras (see the docs). It is the default "+
				"on Linux and Windows. `exec` runs nvidia-smi (the default on macOS and in the "+
				"Linux `-static` build). `demo` serves synthetic data mimicking the "+
				"nvml surface, with no GPU or driver needed, on any platform.").
			Default(defaultBackend()).Enum("exec", "nvml", "demo")
		collectInterval = app.Flag("collect.interval",
			"Interval at which the collection runs in the background, with scrapes serving "+
				"the most recent result. When 0, the collection runs synchronously on each "+
				"scrape instead.").
			Default("0").Duration()
		collectTimeout = app.Flag("collect.timeout",
			"Maximum duration a single collection cycle may take, including all the work "+
				"within it (e.g. the nvidia-smi runs) and the runs at startup. 0 disables "+
				"the bound.").
			Default("10s").Duration()
		collectComputeApps = app.Flag("collect.compute-apps",
			"Also export per-process GPU metrics (from `nvidia-smi -q -d PIDS` and "+
				"`nvidia-smi pmon -c 1` in exec mode, or the compute and MPS NVML calls "+
				"in nvml mode). When the exporter runs in a container, seeing other "+
				"workloads' processes requires sharing the host PID namespace (hostPID "+
				"in Kubernetes, --pid=host in Docker).").
			Default("false").Bool()
		collectGraphicsApps = app.Flag("collect.graphics-apps",
			"Also export per-process metrics for graphics contexts on a GPU. "+
				"When the exporter runs in a container, seeing other workloads' processes "+
				"requires sharing the host PID namespace (hostPID in Kubernetes, --pid=host in Docker).").
			Default("false").Bool()
		demoConfig = app.Flag("demo-config",
			"Path to the demo backend's config file (the fake-nvidia-smi YAML plus an "+
				"extras block, see the docs). Only with --collect.backend=demo, the "+
				"built-in demo setup is used when unset.").
			Default("").String()
		collectComputeAppsMIG = app.Flag("collect.compute-apps-mig",
			"Add MIG attribution labels (gpu_instance_id, compute_instance_id) to the "+
				"per-process metrics (requires --collect.compute-apps or "+
				"--collect.graphics-apps). Opt-in because it changes the label set of "+
				"the per-process series.").
			Default("false").Bool()
		collectComputeAppsIdentity = app.Flag("collect.compute-apps-identity",
			"Add workload identity labels (container_id, systemd_unit) from /proc/<pid>/cgroup "+
				"to the per-process metrics (requires --collect.compute-apps or "+
				"--collect.graphics-apps, and Linux or the demo backend). Opt-in because "+
				"it changes the label set of the per-process series.").
			Default("false").Bool()
		collectSlurmJobsDir = app.Flag("collect.slurm-jobs-dir",
			"Directory containing per-job Slurm GPU allocation files (<job_id>.job) "+
				"written by Slurm prolog/epilog scripts. Enables the nvidia_smi_slurm_job_info "+
				"metric when set (requires Linux or --collect.backend=demo, and cannot be "+
				"combined with a custom --nvidia-smi-command).").
			Default("").String()
		collectPcieThroughput = app.Flag("collect.pcie-throughput",
			"Also export the PCIe TX/RX throughput per GPU on GPUs without whole-GPU GPM "+
				"(requires --collect.backend=nvml, the demo backend and Hopper or newer "+
				"non-MIG GPUs with GPM serve the family regardless). "+
				"Each direction is sampled over a separate 20ms driver counter window, adding "+
				"roughly 40ms per GPU to every collection cycle (~320ms on an 8-GPU node). "+
				"Pairing it with --collect.interval keeps scrapes unaffected.").
			Default("false").Bool()
		shutdownOnErr = app.Flag("shutdown-on-error",
			"Shut down the exporter if there is a fatal collection error "+
				"(a failing nvidia-smi run, or a lost GPU/driver in nvml mode). "+
				"When false, the exporter logs the error and exports it as a metric without crashing.").
			Default("false").Bool()
		enablePprof = app.Flag("web.enable-pprof",
			"Enable pprof endpoints for profiling under /debug/pprof/. "+
				"Only enable this on a trusted network, as it exposes runtime internals.").
			Default("false").Bool()
		scrapeStdout = app.Flag("scrape.stdout",
			"Collect metrics once, write them to stdout in Prometheus text format, "+
				"and exit without starting an HTTP server. Logs go to stderr. "+
				"Web flags and --shutdown-on-error are ignored, and --collect.interval "+
				"must be 0. On the nvml backend, XID events are not collected. On the "+
				"nvml and demo backends, GPM metrics (which need two samples) are absent.").
			Default("false").Bool()
		healthcheck = app.Flag("healthcheck",
			"Probe /-/healthy on the running exporter's --web.listen-address and exit 0 "+
				"on HTTP 200 or non-zero otherwise. Uses HTTPS when --web.config.file enables TLS "+
				"(pass --healthcheck.insecure-skip-verify for self-signed certs or images without "+
				"root CAs), and ignores unrelated flags.").
			Default("false").Bool()
		healthcheckTimeout = app.Flag("healthcheck.timeout",
			"Maximum duration for the --healthcheck HTTP probe to /-/healthy.").
			Default(defaultHealthcheckTimeout.String()).Duration()
		healthcheckInsecureSkipVerify = app.Flag("healthcheck.insecure-skip-verify",
			"Skip TLS certificate verification during --healthcheck HTTPS probes. "+
				"Needed for self-signed certificates, certificates without a loopback SAN, "+
				"or the distroless nossl container image (which carries no root CA bundle).").
			Default("false").Bool()
	)

	promSlogConfig := &promslog.Config{}

	flag.AddFlags(app, promSlogConfig)
	app.Version(version.Print(appName))
	app.HelpFlag.Short('h')

	terminated, err := parseApp(app, args, opts)
	if err != nil || terminated {
		return err
	}

	logger := buildLogger(promSlogConfig, opts.ExtraLogHandler)

	if opts.SetDefaultLogger {
		slog.SetDefault(logger)
	}

	if err := validateHealthcheckTimeout(*healthcheckTimeout); err != nil {
		return err
	}

	if *healthcheck {
		if err := validateHealthcheckFlags(*scrapeStdout, webConfig, opts.WindowsService); err != nil {
			return err
		}

		return runHealthcheck(
			ctx,
			(*webConfig.WebListenAddresses)[0],
			*webConfig.WebConfigFile,
			*network,
			*healthcheckTimeout,
			*healthcheckInsecureSkipVerify,
		)
	}

	if err := validateCollectFlags(*collectInterval, *collectTimeout); err != nil {
		return err
	}

	if err := validateScrapeStdoutFlags(*scrapeStdout, *collectInterval, opts.WindowsService); err != nil {
		return err
	}

	backendFlags := backendFlagSet{
		backend:             *collectBackend,
		nvidiaSmiCommand:    *nvidiaSmiCommand,
		pcieThroughput:      *collectPcieThroughput,
		computeApps:         *collectComputeApps,
		graphicsApps:        *collectGraphicsApps,
		computeAppsMIG:      *collectComputeAppsMIG,
		computeAppsIdentity: *collectComputeAppsIdentity,
		slurmJobsDir:        *collectSlurmJobsDir,
		demoConfig:          *demoConfig,
		goos:                runtime.GOOS,
	}

	if err := validateBackendFlags(backendFlags); err != nil {
		return err
	}

	collectCfg := collectConfig{
		backend:             *collectBackend,
		nvidiaSmiCommand:    *nvidiaSmiCommand,
		qFieldsRaw:          *qFields,
		qFieldsExclude:      *qFieldsExclude,
		interval:            *collectInterval,
		timeout:             *collectTimeout,
		computeApps:         *collectComputeApps,
		graphicsApps:        *collectGraphicsApps,
		computeAppsMIG:      *collectComputeAppsMIG,
		computeAppsIdentity: *collectComputeAppsIdentity,
		slurmJobsDir:        *collectSlurmJobsDir,
		pcieThroughput:      *collectPcieThroughput,
		demoConfig:          *demoConfig,
		oneShot:             *scrapeStdout,
	}

	if *scrapeStdout {
		return runScrapeStdout(ctx, collectCfg, opts.Stdout, logger)
	}

	if err := validateWebFlags(*metricsPath, *maxRequests, *timeoutOffset); err != nil {
		return err
	}

	ctx, serverCancel := context.WithCancelCause(ctx)
	defer serverCancel(nil)

	if *shutdownOnErr {
		collectCfg.onFatal = serverCancel
	}

	eg, ctx := errgroup.WithContext(ctx)

	registry := prometheus.NewRegistry()

	exp, peeker, xids, err := setupExporter(ctx, eg, collectCfg, registry, logger)
	if err != nil {
		return err
	}

	mux, err := newServeMux(ctx, serveMuxConfig{
		metricsPath:   *metricsPath,
		enablePprof:   *enablePprof,
		maxRequests:   *maxRequests,
		timeoutOffset: *timeoutOffset,
		cached:        *collectInterval > 0,
	}, registry, exp, peeker, xids, logger)
	if err != nil {
		return err
	}

	srv := &http.Server{
		ReadHeaderTimeout: *readHeaderTimeout,
		ReadTimeout:       *readTimeout,
		WriteTimeout:      *writeTimeout,
		IdleTimeout:       *idleTimeout,
		Handler:           mux,
		// request contexts descend from the process context, so shutdown also
		// cancels the collections running inside in-flight scrapes instead of
		// waiting out the shutdown grace period behind them
		BaseContext: func(net.Listener) context.Context { return ctx },
	}

	serveHTTP(ctx, eg, srv, webConfig, *network, opts.OnListen, logger)

	if err = eg.Wait(); err != nil {
		return fmt.Errorf("failed to run: %w", err)
	}

	return nil
}

// runScrapeStdout sets up the exporter for a single collection, writes the
// Prometheus text output to out (or os.Stdout when nil), and cancels and joins
// any backend cleanup goroutines before returning.
func runScrapeStdout(
	ctx context.Context,
	cfg collectConfig,
	out io.Writer,
	logger *slog.Logger,
) error {
	if out == nil {
		out = os.Stdout
	}

	runCtx, cancel := context.WithCancel(ctx)
	eg, runCtx := errgroup.WithContext(runCtx)

	// Cancel before waiting so background cleanup goroutines (such as NVML
	// shutdown) run and finish before returning on any path.
	defer func() {
		cancel()

		_ = eg.Wait()
	}()

	registry := prometheus.NewRegistry()

	exp, peeker, _, err := setupExporter(runCtx, eg, cfg, registry, logger)
	if err != nil {
		return err
	}

	return writeScrapeStdout(runCtx, out, registry, exp, peeker)
}

// writeScrapeStdout runs one collection through the exporter, writes the
// resulting Prometheus text families to out, and returns an error when the
// collection did not succeed. When a collection was attempted and failed, its
// health metrics are still written before returning the error so callers see
// the same payload Prometheus would scrape.
func writeScrapeStdout(
	ctx context.Context,
	out io.Writer,
	registry *prometheus.Registry,
	exp *exporter.GPUExporter,
	peeker collect.Peeker,
) error {
	if err := registry.Register(exp); err != nil {
		return fmt.Errorf("failed to register the exporter: %w", err)
	}

	families, err := registry.Gather()
	if err != nil {
		return fmt.Errorf("failed to gather metrics: %w", err)
	}

	snap := peeker.Peek()
	if !snap.Attempted {
		// If the context is cancelled before collection finishes, the snapshot
		// is empty, so do not write anything.
		return scrapeFailureErr(ctx, snap)
	}

	var buf bytes.Buffer

	for _, mf := range families {
		if _, encodeErr := expfmt.MetricFamilyToText(&buf, mf); encodeErr != nil {
			return fmt.Errorf("failed to encode metrics: %w", encodeErr)
		}
	}

	if _, err := out.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("failed to write metrics to stdout: %w", err)
	}

	if !snap.Success {
		return scrapeFailureErr(ctx, snap)
	}

	return nil
}

func scrapeFailureErr(ctx context.Context, snap collect.Snapshot) error {
	if snap.Err != nil {
		return fmt.Errorf("collection failed: %w", snap.Err)
	}

	if ctx.Err() != nil {
		return fmt.Errorf("collection failed: %w", ctx.Err())
	}

	return errors.New("collection failed")
}

// serveHTTP adds the serving goroutine and its shutdown companion to the
// errgroup.
func serveHTTP(
	ctx context.Context,
	eg *errgroup.Group,
	srv *http.Server,
	webConfig *web.FlagConfig,
	network string,
	onListen func([]net.Addr),
	logger *slog.Logger,
) {
	eg.Go(func() error {
		<-ctx.Done()

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()

		logger.Info("shutting down http server")

		//nolint:contextcheck
		if shutdownErr := srv.Shutdown(shutdownCtx); shutdownErr != nil {
			return fmt.Errorf("failed to shutdown http server: %w", shutdownErr)
		}

		return nil
	})

	eg.Go(func() error {
		if runErr := listenAndServe(ctx, srv, webConfig, network, onListen, logger); runErr != nil {
			if !errors.Is(runErr, http.ErrServerClosed) {
				return runErr
			}

			serverCancelCause := context.Cause(ctx)
			if errors.Is(serverCancelCause, context.Canceled) {
				return nil
			}

			return fmt.Errorf("exporter failed: %w", serverCancelCause)
		}

		return nil
	})
}

// backendFlagSet carries the flags whose combinations depend on the chosen
// backend.
type backendFlagSet struct {
	backend             string
	nvidiaSmiCommand    string
	pcieThroughput      bool
	computeApps         bool
	graphicsApps        bool
	computeAppsMIG      bool
	computeAppsIdentity bool
	slurmJobsDir        string
	demoConfig          string
	goos                string
}

// validateBackendFlags rejects flag combinations the chosen backend cannot
// honor, as errors rather than silent ignores.
//
//nolint:cyclop // a flat rule list, one branch per combination
func validateBackendFlags(flags backendFlagSet) error {
	if flags.backend != backendExec && flags.nvidiaSmiCommand != nvidiasmi.DefaultCommand {
		// a custom command signals intent (ssh wrappers, sudo) only the
		// exec backend can honor
		return fmt.Errorf(
			"--nvidia-smi-command cannot be combined with --collect.backend=%s "+
				"(pass --collect.backend=exec to use a custom command)",
			flags.backend,
		)
	}

	if flags.backend == backendExec && flags.pcieThroughput {
		// the throughput counters only exist in the driver library (the
		// demo backend serves the family regardless and accepts the flag
		// as a no-op)
		return errors.New("--collect.pcie-throughput requires --collect.backend=nvml")
	}

	if flags.computeAppsMIG && !flags.computeApps && !flags.graphicsApps {
		return errors.New("--collect.compute-apps-mig requires --collect.compute-apps or --collect.graphics-apps")
	}

	if flags.computeAppsIdentity {
		if !flags.computeApps && !flags.graphicsApps {
			return errors.New(
				"--collect.compute-apps-identity requires --collect.compute-apps or --collect.graphics-apps",
			)
		}

		if flags.nvidiaSmiCommand != nvidiasmi.DefaultCommand {
			// a custom command such as an ssh wrapper returns PIDs from
			// another host or namespace, which would be looked up in the
			// local /proc and misattributed
			return errors.New("--collect.compute-apps-identity cannot be combined with --nvidia-smi-command")
		}

		if flags.goos != "linux" && flags.backend != backendDemo {
			return errors.New("--collect.compute-apps-identity requires Linux or --collect.backend=demo")
		}
	}

	if flags.slurmJobsDir != "" {
		if flags.nvidiaSmiCommand != nvidiasmi.DefaultCommand {
			return errors.New("--collect.slurm-jobs-dir cannot be combined with --nvidia-smi-command")
		}

		if flags.goos != "linux" && flags.backend != backendDemo {
			return errors.New("--collect.slurm-jobs-dir requires Linux or --collect.backend=demo")
		}
	}

	if flags.demoConfig != "" && flags.backend != backendDemo {
		return errors.New("--demo-config requires --collect.backend=demo")
	}

	return nil
}

// parseApp applies the test/doc hooks to the kingpin application, parses args,
// and reports whether a termination hook fired (such as --help or --version).
func parseApp(app *kingpin.Application, args []string, opts Options) (bool, error) {
	terminated := false

	if opts.Terminate != nil {
		app.Terminate(func(code int) {
			terminated = true

			opts.Terminate(code)
		})
	}

	if opts.UsageWriter != nil {
		app.UsageWriter(opts.UsageWriter)
	}

	if _, err := app.Parse(args); err != nil {
		return false, fmt.Errorf("failed to parse the command line: %w", err)
	}

	return terminated, nil
}

// validateCollectFlags rejects the flag values kingpin's types cannot.
func validateCollectFlags(interval, timeout time.Duration) error {
	if interval < 0 {
		return fmt.Errorf("collect.interval must not be negative, got %s", interval)
	}

	if timeout < 0 {
		return fmt.Errorf("collect.timeout must not be negative, got %s", timeout)
	}

	return nil
}

// validateScrapeStdoutFlags rejects combinations that --scrape.stdout cannot
// honor.
func validateScrapeStdoutFlags(scrapeStdout bool, interval time.Duration, windowsService bool) error {
	if !scrapeStdout {
		return nil
	}

	if windowsService {
		return errors.New("--scrape.stdout cannot be used when running as a Windows service")
	}

	if interval > 0 {
		return errors.New("--scrape.stdout cannot be combined with --collect.interval")
	}

	return nil
}

// validateWebFlags rejects the web flag values kingpin's types cannot.
func validateWebFlags(metricsPath string, maxRequests int, timeoutOffset time.Duration) error {
	if err := validateMetricsPath(metricsPath); err != nil {
		return err
	}

	if maxRequests < 0 {
		return fmt.Errorf("web.max-requests must not be negative, got %d", maxRequests)
	}

	if timeoutOffset < 0 {
		return fmt.Errorf("web.timeout-offset must not be negative, got %s", timeoutOffset)
	}

	return nil
}

// reservedPaths are the routes the exporter owns, which the telemetry path
// must not collide with. A trailing slash reserves the whole subtree, no
// trailing slash reserves exactly that path. The pprof subtree is reserved
// even in runs that do not enable pprof, so enabling it later cannot turn a
// working configuration into a startup failure.
var reservedPaths = []string{"/-/healthy", "/-/ready", "/-/gpu-healthy", "/debug/pprof/"}

// validateMetricsPath rejects telemetry path values that would collide with
// the exporter's own routes or make the route registration panic at startup.
func validateMetricsPath(metricsPath string) error {
	if err := validateMetricsPathShape(metricsPath); err != nil {
		return err
	}

	for _, reserved := range reservedPaths {
		subtree := strings.HasSuffix(reserved, "/")
		if metricsPath == strings.TrimSuffix(reserved, "/") || (subtree && strings.HasPrefix(metricsPath, reserved)) {
			return fmt.Errorf("web.telemetry-path %q collides with the exporter's own routes", metricsPath)
		}
	}

	return nil
}

// validateMetricsPathShape rejects malformed telemetry path values. Escapes
// and mux pattern syntax are rejected wholesale rather than interpreted: the
// mux unescapes and parses patterns, so a value like "/-/%68ealthy" or
// "/x{y}" is either a disguised collision or a route that can never be
// matched the way it reads.
func validateMetricsPathShape(metricsPath string) error {
	switch {
	case !strings.HasPrefix(metricsPath, "/"):
		return fmt.Errorf("web.telemetry-path must start with a slash, got %q", metricsPath)
	case metricsPath == "/":
		return errors.New(`web.telemetry-path must not be "/", it would collide with the landing page`)
	case strings.HasSuffix(metricsPath, "/"):
		return fmt.Errorf("web.telemetry-path must not end with a slash, got %q", metricsPath)
	case path.Clean(metricsPath) != metricsPath:
		return fmt.Errorf("web.telemetry-path must be a clean path without empty or relative segments, got %q",
			metricsPath)
	case strings.ContainsAny(metricsPath, "{}%?#"):
		return fmt.Errorf("web.telemetry-path must not contain the characters {}%%?#, got %q", metricsPath)
	case strings.ContainsFunc(metricsPath, unicode.IsSpace):
		return fmt.Errorf("web.telemetry-path must not contain whitespace, got %q", metricsPath)
	default:
		return nil
	}
}

// demoCommand is the placeholder executable name the demo backend's
// in-process runner receives; it is never looked up on PATH (the runner
// answers the prepared command without starting it).
const demoCommand = "demo-nvidia-smi"

// Collection backend names, the values of --collect.backend.
const (
	backendExec = "exec"
	backendNVML = "nvml"
	backendDemo = "demo"
)

// defaultBackend returns the default value of --collect.backend for this build:
// nvml wherever the native NVML backend is compiled in (Linux with cgo and
// Windows), and exec everywhere else (macOS, FreeBSD, and static Linux builds).
func defaultBackend() string {
	if nvmlnative.Available {
		return backendNVML
	}

	return backendExec
}

// collectConfig carries the collection-related settings from the flags to the
// exporter setup.
type collectConfig struct {
	backend             string
	nvidiaSmiCommand    string
	qFieldsRaw          string
	qFieldsExclude      string
	interval            time.Duration
	timeout             time.Duration
	computeApps         bool
	graphicsApps        bool
	computeAppsMIG      bool
	computeAppsIdentity bool
	slurmJobsDir        string
	pcieThroughput      bool
	demoConfig          string
	oneShot             bool
	onFatal             func(error)
}

// setupExporter resolves the query fields, builds the collection source
// (adding the background collector to the errgroup when an interval is set),
// and builds the exporter. The exporter itself is returned instead of
// registered here so newMetricsHandler can register it once directly in cached
// mode or in reusable per-scrape slots in live mode. The given registry gets
// the collectors whose output is scrape-independent.
//
//nolint:ireturn // returns the collection peeker and XID source interfaces for the health endpoint
func setupExporter(
	ctx context.Context,
	eg *errgroup.Group,
	cfg collectConfig,
	registry *prometheus.Registry,
	logger *slog.Logger,
) (*exporter.GPUExporter, collect.Peeker, exporter.XIDSource, error) {
	resolved, query, xids, exitCodeMetric, err := setupBackend(ctx, eg, cfg, logger)
	if err != nil {
		return nil, nil, nil, err
	}

	if cfg.computeAppsIdentity && cfg.backend != backendDemo {
		query = wrapWithProcessIdentity(os.DirFS("/proc"), query)
	}

	if cfg.slurmJobsDir != "" {
		query = wrapWithSlurmJobs(slurm.NewReader(cfg.slurmJobsDir, logger), query)
	}

	src, peeker := newCollectionSource(ctx, eg, cfg, query, logger)
	exp := exporter.New(
		ctx, exporter.DefaultPrefix, resolved, src, buildFeatures(cfg, xids != nil), xids, exitCodeMetric, logger,
	)

	// In one-shot stdout mode, omit go_* and process_* so output can be fed
	// straight into node_exporter's textfile collector without colliding with
	// node_exporter's own Go and process collectors.
	sharedCollectors := []prometheus.Collector{
		clientversion.NewCollector(appName),
	}
	if !cfg.oneShot {
		// the go and process collectors keep the exposed families identical to
		// what the default registry used to serve
		sharedCollectors = append(sharedCollectors,
			collectors.NewGoCollector(),
			collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		)
	}

	for _, collector := range sharedCollectors {
		if err = registry.Register(collector); err != nil {
			return nil, nil, nil, fmt.Errorf("failed to register collector: %w", err)
		}
	}

	return exp, peeker, xids, nil
}

//nolint:ireturn // returns the collection source and peeker interfaces
func newCollectionSource(
	ctx context.Context,
	eg *errgroup.Group,
	cfg collectConfig,
	query collect.QueryFunc,
	logger *slog.Logger,
) (collect.Source, collect.Peeker) {
	if cfg.interval > 0 {
		cached := collect.NewCached(query, cfg.interval, cfg.timeout, cfg.onFatal, logger)

		eg.Go(func() error { return cached.Run(ctx) })

		return cached, cached
	}

	live := collect.NewLive(query, cfg.timeout, cfg.onFatal, logger)

	return live, live
}

func buildFeatures(cfg collectConfig, hasXIDs bool) exporter.Features {
	extrasCapable := cfg.backend == backendNVML || cfg.backend == backendDemo
	// families whose source exists on Linux only: the demo backend serves
	// them everywhere, the nvml backend describes them only where it can
	// fill them
	linuxOnly := cfg.backend == backendDemo ||
		(cfg.backend == backendNVML && runtime.GOOS == "linux")

	return exporter.Features{
		ComputeApps:              cfg.computeApps,
		GraphicsApps:             cfg.graphicsApps,
		ComputeAppMIGLabels:      cfg.computeAppsMIG,
		ComputeAppIdentityLabels: cfg.computeAppsIdentity,
		// the extras families exist in the nvml backend and its demo twin.
		// Non-MIG Hopper+ GPUs fill PCIe throughput from GPM without sleeping.
		PCIeThroughput:              cfg.pcieThroughput || extrasCapable,
		PCIeReplays:                 extrasCapable,
		PCIeErrors:                  extrasCapable,
		NVLink:                      extrasCapable,
		C2CLinks:                    extrasCapable,
		PerfPolicyViolations:        extrasCapable,
		GPM:                         extrasCapable,
		Energy:                      extrasCapable,
		MIG:                         extrasCapable,
		XIDEvents:                   hasXIDs,
		Fans:                        extrasCapable,
		BAR1:                        extrasCapable,
		TemperatureThresholds:       extrasCapable,
		TemperatureTLimitThresholds: extrasCapable,
		PowerSource:                 extrasCapable,
		RepairStatus:                extrasCapable,
		VirtualizationMode:          extrasCapable,
		PowerMizerMode:              extrasCapable,
		// the sysfs runtime PM counters and the host vGPU driver calls
		PCIeRuntimePM: linuxOnly,
		VGPU:          linuxOnly,
		SlurmJobs:     cfg.slurmJobsDir != "",
	}
}

// setupBackend resolves the query fields and builds the collection function
// for the configured backend. The exec backend resolves fields by asking
// nvidia-smi; the nvml backend resolves against its compiled catalog and
// reports collection status as an NVML return code under its own metric
// name.
//
//nolint:ireturn // the exec backend has no XID source, a nil interface is the point
func setupBackend(
	ctx context.Context,
	eg *errgroup.Group,
	cfg collectConfig,
	logger *slog.Logger,
) (nvidiasmi.ResolvedFields, collect.QueryFunc, exporter.XIDSource, exporter.ExitCodeMetric, error) {
	if cfg.backend == backendNVML {
		return setupNVMLBackend(ctx, eg, cfg, logger)
	}

	if cfg.backend == backendDemo {
		return setupDemoBackend(ctx, cfg, logger)
	}

	resolved, err := nvidiasmi.ResolveFields(
		ctx,
		cfg.nvidiaSmiCommand,
		cfg.qFieldsRaw,
		cfg.qFieldsExclude,
		cfg.timeout,
		nvidiasmi.DefaultRunFunc,
		logger,
	)
	if err != nil {
		return nvidiasmi.ResolvedFields{}, nil, nil, exporter.ExitCodeMetric{},
			fmt.Errorf("failed to resolve query fields: %w", err)
	}

	// Read the CUDA version at startup and refresh it only when the table's
	// driver_version changes across an online driver upgrade.
	cudaVersion := nvidiasmi.QueryCudaVersion(
		ctx, cfg.nvidiaSmiCommand, cfg.timeout, nvidiasmi.DefaultRunFunc, logger)

	query := buildQueryFunc(cfg, resolved, cudaVersion, nvidiasmi.DefaultRunFunc, logger)

	return resolved, query, nil, exporter.ExecExitCodeMetric, nil
}

// setupNVMLBackend wires the nvml flavor: field resolution against the
// compiled catalog, driver shutdown tied to the application lifetime, and the
// XID watcher running beside the collection cycles.
//
//nolint:ireturn // the backend implements the XID source interface
func setupNVMLBackend(
	ctx context.Context,
	eg *errgroup.Group,
	cfg collectConfig,
	logger *slog.Logger,
) (nvidiasmi.ResolvedFields, collect.QueryFunc, exporter.XIDSource, exporter.ExitCodeMetric, error) {
	backend, err := nvmlnative.New(logger)
	if err != nil {
		return nvidiasmi.ResolvedFields{}, nil, nil, exporter.ExitCodeMetric{},
			fmt.Errorf("failed to set up the nvml backend: %w", err)
	}

	resolved, err := nvmlnative.Resolve(
		cfg.qFieldsRaw, cfg.qFieldsExclude, backend.DriverVersion(), logger)
	if err != nil {
		backend.Close()

		return nvidiasmi.ResolvedFields{}, nil, nil, exporter.ExitCodeMetric{},
			fmt.Errorf("failed to resolve query fields: %w", err)
	}

	// tie NVML shutdown to the application lifetime, best-effort: a
	// collection stuck inside the driver makes Close skip the shutdown
	// call rather than delay process exit
	eg.Go(func() error {
		<-ctx.Done()

		backend.Close()

		return nil
	})

	var xids exporter.XIDSource

	if !cfg.oneShot {
		superviseXIDWatcher(ctx, eg, backend, logger)
		xids = backend
	}

	opts := nvmlCollectOptions(cfg)

	return resolved, backend.QueryFunc(resolved, opts), xids, exporter.NVMLReturnCodeMetric, nil
}

func nvmlCollectOptions(cfg collectConfig) nvmlnative.CollectOptions {
	onLinux := runtime.GOOS == "linux"

	return nvmlnative.CollectOptions{
		ComputeApps:                 cfg.computeApps,
		GraphicsApps:                cfg.graphicsApps,
		PCIeThroughput:              cfg.pcieThroughput,
		PCIeReplays:                 true,
		PCIeErrors:                  true,
		NVLink:                      true,
		C2CLinks:                    true,
		PerfPolicyViolations:        true,
		GPM:                         true,
		Energy:                      true,
		MIG:                         true,
		Fans:                        true,
		BAR1:                        true,
		TemperatureThresholds:       true,
		TemperatureTLimitThresholds: true,
		PowerSource:                 true,
		RepairStatus:                true,
		VirtualizationMode:          true,
		PowerMizerMode:              true,
		PCIeRuntimePM:               onLinux,
		VGPU:                        onLinux,
	}
}

// setupDemoBackend wires the demo flavor: the exec pipeline running against
// the in-process fake, wrapped so every cycle works from one immutable
// configuration snapshot and carries the synthesized extras families. The
// served surface mimics the nvml flavor.
//
//nolint:ireturn // the exec backend has no XID source, a nil interface is the point
func setupDemoBackend(
	ctx context.Context,
	cfg collectConfig,
	logger *slog.Logger,
) (nvidiasmi.ResolvedFields, collect.QueryFunc, exporter.XIDSource, exporter.ExitCodeMetric, error) {
	logger.Warn("demo mode: serving synthetic data, not a real GPU")

	source := fakesmi.CaptureSource{FS: demodata.FS, Default: demodata.Default}

	backend, err := demo.New(source, cfg.demoConfig, logger)
	if err != nil {
		return nvidiasmi.ResolvedFields{}, nil, nil, exporter.ExitCodeMetric{},
			fmt.Errorf("failed to set up the demo backend: %w", err)
	}

	runFunc := backend.RunFunc()

	resolved, err := nvidiasmi.ResolveFields(
		ctx, demoCommand, cfg.qFieldsRaw, cfg.qFieldsExclude, cfg.timeout, runFunc, logger)
	if err != nil {
		return nvidiasmi.ResolvedFields{}, nil, nil, exporter.ExitCodeMetric{},
			fmt.Errorf("failed to resolve query fields: %w", err)
	}

	cudaVersion := nvidiasmi.QueryCudaVersion(ctx, demoCommand, cfg.timeout, runFunc, logger)

	demoCfg := cfg
	demoCfg.nvidiaSmiCommand = demoCommand
	demoCfg.graphicsApps = false

	query := backend.WrapQueryFunc(buildQueryFunc(demoCfg, resolved, cudaVersion, runFunc, logger))

	return resolved, query, backend, exporter.NVMLReturnCodeMetric, nil
}

// superviseXIDWatcher runs the XID watcher beside the collection cycles for
// the whole application lifetime; it returns nil on shutdown and never fails
// the group. The watcher is supervised rather than joined directly: a driver
// call that ignores its own bound must not hang process exit, which is the
// ultimate cleanup (same rule as the shutdown handling).
func superviseXIDWatcher(
	ctx context.Context,
	eg *errgroup.Group,
	backend *nvmlnative.Backend,
	logger *slog.Logger,
) {
	eg.Go(func() error {
		done := make(chan struct{})

		go func() {
			defer close(done)

			_ = backend.RunXIDWatcher(ctx)
		}()

		select {
		case <-done:
			return nil
		case <-ctx.Done():
		}

		select {
		case <-done:
		case <-time.After(xidWatcherExitGrace):
			logger.Warn("abandoning the XID watcher: stuck inside the driver")
		}

		return nil
	})
}

const driverVersionField nvidiasmi.QField = "driver_version"

// buildQueryFunc builds the collection cycle: the GPU query, plus the
// per-process query when enabled. The returned error and exit code describe
// the GPU query alone. The per-process query fails softly inside the Reading,
// per the contract on collect.QueryFunc.
func buildQueryFunc(
	cfg collectConfig,
	resolved nvidiasmi.ResolvedFields,
	initialCudaVersion string,
	runFunc nvidiasmi.RunFunc,
	logger *slog.Logger,
) collect.QueryFunc {
	cudaCache := &cudaVersionCache{version: strings.Clone(initialCudaVersion)}

	return func(queryCtx context.Context) (collect.Reading, int, error) {
		table, exitCode, err := nvidiasmi.Query(
			queryCtx, cfg.nvidiaSmiCommand, resolved.Query, runFunc)
		if err != nil {
			return collect.Reading{}, exitCode, fmt.Errorf("failed to query gpus: %w", err)
		}

		reading := collect.Reading{Table: table}
		reading.Extras.CUDAVersion = cudaCache.resolve(
			queryCtx, cfg.nvidiaSmiCommand, table, runFunc, logger,
		)

		collectExecApps(queryCtx, cfg, table, &reading, runFunc, logger)

		return reading, exitCode, nil
	}
}

type cudaVersionCache struct {
	mu      sync.Mutex
	version string
	driver  string
}

func (c *cudaVersionCache) resolve(
	ctx context.Context,
	command string,
	table *nvidiasmi.Table,
	runFunc nvidiasmi.RunFunc,
	logger *slog.Logger,
) string {
	driverVer := tableDriverVersion(table)

	c.mu.Lock()
	curVersion := c.version
	curDriver := c.driver

	if driverVer == "" {
		c.mu.Unlock()

		return curVersion
	}

	if curDriver == "" && curVersion != "" {
		c.driver = strings.Clone(driverVer)
		c.mu.Unlock()

		return curVersion
	}

	if driverVer == curDriver {
		c.mu.Unlock()

		return curVersion
	}
	c.mu.Unlock()

	refreshed := nvidiasmi.QueryCudaVersion(ctx, command, 0, runFunc, logger)

	c.mu.Lock()
	if refreshed != "" {
		c.version = strings.Clone(refreshed)
		c.driver = strings.Clone(driverVer)
	}

	res := c.version
	c.mu.Unlock()

	return res
}

func tableDriverVersion(table *nvidiasmi.Table) string {
	if table == nil {
		return ""
	}

	for _, row := range table.Rows {
		raw := strings.TrimSpace(row.QFieldToCells[driverVersionField].RawValue)
		if raw != "" && !nvidiasmi.IsKnownAbsentValue(raw) {
			return raw
		}
	}

	return ""
}

func collectExecApps(
	ctx context.Context,
	cfg collectConfig,
	table *nvidiasmi.Table,
	reading *collect.Reading,
	runFunc nvidiasmi.RunFunc,
	logger *slog.Logger,
) {
	if !cfg.computeApps && !cfg.graphicsApps {
		return
	}

	reading.AppsAttempted = cfg.computeApps
	reading.GraphicsAppsAttempted = cfg.graphicsApps

	procs, err := nvidiasmi.QueryProcesses(ctx, cfg.nvidiaSmiCommand, table, runFunc, logger)
	if err != nil {
		applyExecAppsError(cfg, reading, err)

		return
	}

	applyExecAppsResult(cfg, reading, procs)

	if cfg.backend != backendDemo && (len(reading.Apps) > 0 || len(reading.GraphicsApps) > 0) {
		nvidiasmi.AttachPmonUtilization(
			ctx, cfg.nvidiaSmiCommand, table, reading.Apps, reading.GraphicsApps, runFunc, logger,
		)
	}
}

func applyExecAppsError(cfg collectConfig, reading *collect.Reading, err error) {
	if cfg.computeApps {
		reading.AppsErr = err
	}

	if cfg.graphicsApps {
		reading.GraphicsAppsErr = err
	}
}

func applyExecAppsResult(cfg collectConfig, reading *collect.Reading, procs nvidiasmi.ProcessList) {
	if cfg.computeApps {
		reading.Apps = procs.Compute
		reading.AppsSuccess = true
	}

	if cfg.graphicsApps {
		reading.GraphicsApps = procs.Graphics
		reading.GraphicsAppsSuccess = true
	}
}

type procIdentity struct {
	containerID string
	systemdUnit string
}

// wrapWithProcessIdentity enriches every collected compute and graphics
// process in the reading with its cgroup workload identity before the
// snapshot is stored. A collection-local map deduplicates reads when a
// process holds contexts on several GPUs or in both lists.
func wrapWithProcessIdentity(procFS fs.FS, inner collect.QueryFunc) collect.QueryFunc {
	return func(ctx context.Context) (collect.Reading, int, error) {
		reading, code, err := inner(ctx)
		if err != nil {
			return reading, code, err
		}

		cache := make(map[string]procIdentity, len(reading.Apps)+len(reading.GraphicsApps))
		enrichAppsIdentity(ctx, procFS, reading.Apps, cache)
		enrichAppsIdentity(ctx, procFS, reading.GraphicsApps, cache)

		return reading, code, nil
	}
}

func enrichAppsIdentity(
	ctx context.Context,
	procFS fs.FS,
	apps []nvidiasmi.ComputeApp,
	cache map[string]procIdentity,
) {
	for idx := range apps {
		if ctx.Err() != nil {
			return
		}

		// When the exporter runs in a container without hostPID, the
		// driver reports host PIDs whose process name resolves to
		// [Not Found]. Skipping /proc/<pid>/cgroup avoids opening a
		// file that is already known to be absent in this namespace.
		if strings.EqualFold(strings.TrimSpace(apps[idx].ProcessName), "[Not Found]") {
			continue
		}

		pid := apps[idx].PID

		id, ok := cache[pid]
		if !ok {
			cid, unit := nvidiasmi.ReadProcessIdentity(procFS, pid)
			id = procIdentity{containerID: cid, systemdUnit: unit}
			cache[pid] = id
		}

		apps[idx].ContainerID = id.containerID
		apps[idx].SystemdUnit = id.systemdUnit
	}
}

// wrapWithSlurmJobs reads active Slurm job allocation files from the configured
// directory and attaches resolved entries to Extras.SlurmJobs in the same
// collection cycle as the GPU table so live and cached snapshots stay aligned.
func wrapWithSlurmJobs(reader *slurm.Reader, inner collect.QueryFunc) collect.QueryFunc {
	return func(ctx context.Context) (collect.Reading, int, error) {
		reading, code, err := inner(ctx)
		if err != nil {
			return reading, code, err
		}

		reading.Extras.SlurmJobs = reader.Read(ctx, reading.Table, reading.Extras.MIG)

		return reading, code, nil
	}
}

// defaultLiveSlotCap caps the number of retained live-mode scrape slots when
// --web.max-requests is 0 (unlimited).
const defaultLiveSlotCap = 8

// serveMuxConfig carries the web flags into the mux construction.
type serveMuxConfig struct {
	metricsPath   string
	enablePprof   bool
	maxRequests   int
	timeoutOffset time.Duration
	cached        bool
}

// newServeMux builds the HTTP mux: the landing page on exactly the root path
// (anything unknown is a 404), the metrics endpoint, the health endpoints and
// optionally pprof.
func newServeMux(
	ctx context.Context,
	cfg serveMuxConfig,
	registry *prometheus.Registry,
	exp *exporter.GPUExporter,
	peeker collect.Peeker,
	xids exporter.XIDSource,
	logger *slog.Logger,
) (*http.ServeMux, error) {
	mux := http.NewServeMux()

	landingPage, err := web.NewLandingPage(web.LandingConfig{
		Name:        "Nvidia GPU Exporter",
		Description: "Prometheus exporter for Nvidia GPUs, using nvidia-smi.",
		Version:     version.Info(),
		Links: []web.LandingLinks{
			{Address: cfg.metricsPath, Text: "Metrics"},
		},
		Profiling: strconv.FormatBool(cfg.enablePprof),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create the landing page: %w", err)
	}

	metricsHandler, err := newMetricsHandler(ctx, cfg, registry, exp, logger)
	if err != nil {
		return nil, err
	}

	mux.Handle("GET /{$}", landingPage)
	mux.Handle("GET "+cfg.metricsPath, metricsHandler)

	// process-level health checks: reachable means healthy. Deliberately
	// independent of collection success, a host whose nvidia-smi is failing
	// must stay scrapeable so the health metrics can report the failure.
	mux.HandleFunc("GET /-/healthy", healthHandler("Healthy"))
	mux.HandleFunc("GET /-/ready", healthHandler("Ready"))
	mux.HandleFunc("GET /-/gpu-healthy", gpuHealthHandler(peeker, xids))

	if cfg.enablePprof {
		logger.Info("pprof endpoints enabled")
		registerPprof(mux)
	}

	return mux, nil
}

// scrapeSlot holds a pre-registered exporter copy and HTTP handler for one
// in-flight live scrape, avoiding per-scrape Registry/Register/HandlerFor
// allocations and Gatherers re-hashing while still bounding each scrape by its
// own request context.
type scrapeSlot struct {
	exp     *exporter.GPUExporter
	handler http.Handler
}

type scrapeSlotPool struct {
	mu       sync.Mutex
	free     []*scrapeSlot
	cap      int
	idleCtx  context.Context //nolint:containedctx // long-lived process context for idle slots
	base     *exporter.GPUExporter
	sharedTG prometheus.TransactionalGatherer
	opts     promhttp.HandlerOpts
}

func newScrapeSlotPool(
	ctx context.Context,
	registry *prometheus.Registry,
	exp *exporter.GPUExporter,
	opts promhttp.HandlerOpts,
	maxSlots int,
) (*scrapeSlotPool, error) {
	if maxSlots <= 0 || maxSlots > defaultLiveSlotCap {
		maxSlots = defaultLiveSlotCap
	}

	pool := &scrapeSlotPool{
		free:     make([]*scrapeSlot, 0, maxSlots),
		cap:      maxSlots,
		idleCtx:  ctx,
		base:     exp,
		sharedTG: prometheus.ToTransactionalGatherer(registry),
		opts:     opts,
	}

	// Build one slot up front so any registration error surfaces at startup
	// and the first scrape runs warm.
	slot, err := pool.newSlot()
	if err != nil {
		return nil, err
	}

	pool.free = append(pool.free, slot)

	return pool, nil
}

func (p *scrapeSlotPool) newSlot() (*scrapeSlot, error) {
	scoped := p.base.WithContext(p.idleCtx)

	slotReg := prometheus.NewRegistry()
	if err := slotReg.Register(scoped); err != nil {
		return nil, fmt.Errorf("failed to register the exporter: %w", err)
	}

	// The shared registry (go_*, process_*, promhttp_*, build_info) and the
	// exporter registry (nvidia_smi_*) own disjoint metric family names, so
	// MultiTRegistry merges them with a single sort and no re-hashing.
	gatherer := prometheus.NewMultiTRegistry(p.sharedTG, prometheus.ToTransactionalGatherer(slotReg))

	return &scrapeSlot{
		exp:     scoped,
		handler: promhttp.HandlerForTransactional(gatherer, p.opts),
	}, nil
}

func (p *scrapeSlotPool) acquire() (*scrapeSlot, error) {
	p.mu.Lock()
	if n := len(p.free); n > 0 {
		slot := p.free[n-1]
		p.free[n-1] = nil
		p.free = p.free[:n-1]
		p.mu.Unlock()

		return slot, nil
	}
	p.mu.Unlock()

	return p.newSlot()
}

func (p *scrapeSlotPool) release(slot *scrapeSlot) {
	slot.exp.SetContext(p.idleCtx)

	p.mu.Lock()
	if len(p.free) < p.cap {
		p.free = append(p.free, slot)
	}
	p.mu.Unlock()
}

// newMetricsHandler builds the metrics endpoint. In cached mode the collector
// does not depend on the request context, so it is registered once directly on
// the shared registry. In live mode each scrape acquires a pre-registered slot
// so it can pass its own scrape deadline into Collect without rebuilding the
// registry or promhttp handler on every request.
func newMetricsHandler(
	ctx context.Context,
	cfg serveMuxConfig,
	registry *prometheus.Registry,
	exp *exporter.GPUExporter,
	logger *slog.Logger,
) (http.Handler, error) {
	opts := promhttp.HandlerOpts{
		ErrorLog:      promhttpLogger{logger: logger},
		ErrorHandling: promhttp.HTTPErrorOnError,
		Registry:      registry,
	}

	var handler http.Handler

	if cfg.cached {
		if err := registry.Register(exp); err != nil {
			return nil, fmt.Errorf("failed to register the exporter: %w", err)
		}

		handler = promhttp.HandlerFor(registry, opts)
	} else {
		pool, err := newScrapeSlotPool(ctx, registry, exp, opts, cfg.maxRequests)
		if err != nil {
			return nil, err
		}

		// the scrape context is derived from the request context, the linter just
		// cannot see it through the helper
		//nolint:contextcheck
		handler = http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
			ctx, cancel := scrapeContext(req, cfg.timeoutOffset)
			defer cancel()

			slot, acquireErr := pool.acquire()
			if acquireErr != nil {
				logger.Error("failed to register the exporter for a scrape", "err", acquireErr)
				http.Error(writer, "failed to register the exporter", http.StatusInternalServerError)

				return
			}
			defer pool.release(slot)

			slot.exp.SetContext(ctx)

			// the scrape deadline travels through the context-scoped collector;
			// stamping it onto the request as well is defensive (promhttp does
			// not currently read the request context)
			slot.handler.ServeHTTP(writer, req.WithContext(ctx))
		})
	}

	return promhttp.InstrumentMetricHandler(registry, limitConcurrency(handler, cfg.maxRequests, logger)), nil
}

// scrapeContext bounds a scrape by the timeout Prometheus advertises for it,
// minus the configured offset, on top of the request's own lifetime (which
// already ends on client disconnect). A missing, malformed or too-small
// advertised value adds no deadline, leaving the collection timeout as the
// only bound, so a bad header can never make things stricter than no header.
func scrapeContext(req *http.Request, offset time.Duration) (context.Context, context.CancelFunc) {
	raw := req.Header.Get(scrapeTimeoutHeader)
	if raw == "" {
		return req.Context(), func() {}
	}

	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil || !(seconds > 0) || seconds > maxScrapeTimeoutSeconds {
		return req.Context(), func() {}
	}

	timeout := time.Duration(seconds*float64(time.Second)) - offset
	if timeout <= 0 {
		return req.Context(), func() {}
	}

	return context.WithTimeout(req.Context(), timeout)
}

// limitConcurrency bounds the number of scrapes served at once, so overload
// (scrapes piling up behind a slow or wedged collection) turns into immediate
// 503s instead of an unbounded queue of goroutines and connections.
func limitConcurrency(next http.Handler, limit int, logger *slog.Logger) http.Handler {
	if limit <= 0 {
		return next
	}

	slots := make(chan struct{}, limit)

	return http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()

			next.ServeHTTP(writer, req)
		default:
			logger.Warn("refused a scrape: concurrent request limit reached", "limit", limit)
			http.Error(writer, fmt.Sprintf("limit of %d concurrent requests reached, try again later", limit),
				http.StatusServiceUnavailable)
		}
	})
}

// healthHandler answers a health endpoint. The check is process-level: being
// served at all is what it reports.
func healthHandler(status string) http.HandlerFunc {
	body := []byte("Nvidia GPU Exporter is " + status + ".\n")

	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")

		_, _ = w.Write(body)
	}
}

// gpuHealthHandler answers the cached GPU health endpoint (/-/gpu-healthy). It
// reads the latest completed snapshot without triggering a new collection and
// reports 200 OK when all GPUs are healthy, or 503 Service Unavailable with
// one line per failing condition.
func gpuHealthHandler(peeker collect.Peeker, xids exporter.XIDSource) http.HandlerFunc {
	okBody := []byte("Nvidia GPU Exporter GPUs are Healthy.\n")

	return func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")

		reasons := evaluateGPUHealth(peeker.Peek(), xids)
		if len(reasons) > 0 {
			writer.WriteHeader(http.StatusServiceUnavailable)
			_, _ = writer.Write([]byte(strings.Join(reasons, "\n") + "\n"))

			return
		}

		_, _ = writer.Write(okBody)
	}
}

// evaluateGPUHealth checks the latest snapshot and accumulated XID events for
// node-level GPU failures, returning a slice of plain-text reasons (empty when
// healthy).
//
//nolint:cyclop // four independent health checks
func evaluateGPUHealth(snapshot collect.Snapshot, xids exporter.XIDSource) []string {
	var reasons []string

	switch {
	case !snapshot.Attempted:
		reasons = append(reasons, "no collection has completed yet")
	case !snapshot.Success:
		reasons = append(reasons, "most recent collection failed")
	}

	if snapshot.Table != nil {
		for _, row := range snapshot.Table.Rows {
			uuid := nvidiasmi.NormalizeUUID(row.QFieldToCells[nvidiasmi.UUIDQField].RawValue)

			if cell, ok := row.QFieldToCells[nvidiasmi.GPURecoveryActionQField]; ok {
				val, err := nvidiasmi.TransformFieldValue(nvidiasmi.GPURecoveryActionQField, cell.RawValue, 1)
				if err == nil && val > 0 {
					reasons = append(reasons, fmt.Sprintf(
						"gpu %s requires recovery action (%s)", uuid, strings.TrimSpace(cell.RawValue)))
				}
			}
		}
	}

	for _, uuid := range snapshot.MissingUUIDs {
		reasons = append(reasons, fmt.Sprintf("gpu %s disappeared since startup", uuid))
	}

	if xids != nil {
		for _, counter := range xids.XIDCounts() {
			if counter.Count > 0 && isFatalXID(counter.XID) {
				reasons = append(reasons, fmt.Sprintf(
					"gpu %s observed fatal XID %d (count %d)", counter.UUID, counter.XID, counter.Count))
			}
		}
	}

	return reasons
}

// isFatalXID reports whether the XID code is a reset- or reboot-class hardware
// fault (matching the chart's NvidiaGpuXidErrorFatal alert set).
func isFatalXID(xid uint64) bool {
	switch xid {
	case 48, 62, 64, 74, 79, 95, 119, 120:
		return true
	default:
		return false
	}
}

// promhttpLogger adapts the exporter's logger to the promhttp error log
// interface, so errors gathering or encoding the metrics land in the
// exporter's own logs instead of vanishing.
type promhttpLogger struct {
	logger *slog.Logger
}

func (l promhttpLogger) Println(v ...any) {
	l.logger.Error(strings.TrimSuffix(fmt.Sprintln(v...), "\n"))
}

// registerPprof wires up the net/http/pprof handlers on the given mux.
func registerPprof(mux *http.ServeMux) {
	mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
}

// buildLogger creates the application logger, optionally tee'ing records into
// an additional handler. The extra handler mirrors logs into the Windows event
// log when running as a service.
func buildLogger(cfg *promslog.Config, extraHandler slog.Handler) *slog.Logger {
	logger := promslog.New(cfg)
	if extraHandler == nil {
		return logger
	}

	// Mirror records into the extra handler (the Windows event log) at the same
	// level as the primary logger, so --log.level applies to both sinks instead
	// of the event log keeping its own fixed level.
	mirrored := &leveledHandler{leveler: cfg.Level, handler: extraHandler}

	return slog.New(newMultiHandler(logger.Handler(), mirrored))
}

// leveledHandler gates an inner handler at a shared level. It lets a tee'd sink
// follow a configured level (the same Leveler the primary logger uses) rather
// than deciding its own.
type leveledHandler struct {
	leveler slog.Leveler
	handler slog.Handler
}

func (h *leveledHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.leveler.Level()
}

func (h *leveledHandler) Handle(ctx context.Context, record slog.Record) error {
	//nolint:wrapcheck // delegates to the wrapped handler, which wraps its own errors.
	return h.handler.Handle(ctx, record)
}

func (h *leveledHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &leveledHandler{leveler: h.leveler, handler: h.handler.WithAttrs(attrs)}
}

func (h *leveledHandler) WithGroup(name string) slog.Handler {
	return &leveledHandler{leveler: h.leveler, handler: h.handler.WithGroup(name)}
}

// multiHandler fans a slog record out to several handlers. It lets the exporter
// keep logging to its configured output while also mirroring records into the
// Windows event log when running as a service.
type multiHandler struct {
	handlers []slog.Handler
}

func newMultiHandler(handlers ...slog.Handler) *multiHandler {
	return &multiHandler{handlers: handlers}
}

func (m *multiHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range m.handlers {
		if h.Enabled(ctx, level) {
			return true
		}
	}

	return false
}

func (m *multiHandler) Handle(ctx context.Context, record slog.Record) error {
	var err error

	for _, h := range m.handlers {
		if !h.Enabled(ctx, record.Level) {
			continue
		}

		if handleErr := h.Handle(ctx, record.Clone()); handleErr != nil {
			err = errors.Join(err, handleErr)
		}
	}

	return err
}

func (m *multiHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	handlers := make([]slog.Handler, len(m.handlers))
	for i, h := range m.handlers {
		handlers[i] = h.WithAttrs(attrs)
	}

	return &multiHandler{handlers: handlers}
}

func (m *multiHandler) WithGroup(name string) slog.Handler {
	handlers := make([]slog.Handler, len(m.handlers))
	for i, h := range m.handlers {
		handlers[i] = h.WithGroup(name)
	}

	return &multiHandler{handlers: handlers}
}

// listenAndServe is the same as web.ListenAndServe but supports passing the
// network stack as an argument and reporting the bound addresses.
func listenAndServe(
	ctx context.Context,
	server *http.Server,
	flags *web.FlagConfig,
	network string,
	onListen func([]net.Addr),
	logger *slog.Logger,
) (retErr error) {
	if *flags.WebSystemdSocket {
		logger.Info("listening on systemd activated listeners instead of port listeners")

		listeners, err := activation.Listeners()
		if err != nil {
			return fmt.Errorf("failed to get activation listeners: %w", err)
		}

		if len(listeners) < 1 {
			return errors.New("no socket activation file descriptors found")
		}

		notifyListen(listeners, onListen)

		if err = web.ServeMultiple(listeners, server, flags, logger); err != nil {
			return fmt.Errorf("failed to serve: %w", err)
		}

		return nil
	}

	listeners := make([]net.Listener, 0, len(*flags.WebListenAddresses))

	for _, address := range *flags.WebListenAddresses {
		var lc net.ListenConfig

		listener, err := lc.Listen(ctx, network, address)
		if err != nil {
			return fmt.Errorf("failed to listen on %s: %w", address, err)
		}

		listeners = append(listeners, listener)
	}

	defer func() {
		for _, listener := range listeners {
			if err := listener.Close(); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("failed to close listener: %w", err))
			}
		}
	}()

	notifyListen(listeners, onListen)

	if err := web.ServeMultiple(listeners, server, flags, logger); err != nil {
		return fmt.Errorf("failed to serve: %w", err)
	}

	return nil
}

// notifyListen reports the bound listener addresses to the onListen hook.
func notifyListen(listeners []net.Listener, onListen func([]net.Addr)) {
	if onListen == nil {
		return
	}

	addrs := make([]net.Addr, 0, len(listeners))
	for _, listener := range listeners {
		addrs = append(addrs, listener.Addr())
	}

	onListen(addrs)
}
