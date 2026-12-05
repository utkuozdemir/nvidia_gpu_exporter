package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/neilotoole/slogt/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/exporter"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvidiasmi"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvmlnative"
)

func TestRunHelpUsageWriter(t *testing.T) {
	t.Parallel()

	var (
		buf      bytes.Buffer
		exitCode = -1
	)

	err := Run(t.Context(), []string{"--help"}, Options{
		UsageWriter: &buf,
		Terminate:   func(code int) { exitCode = code },
	})
	require.NoError(t, err)
	assert.Equal(t, 0, exitCode)
	assert.Contains(t, buf.String(), "usage: nvidia_gpu_exporter")
}

func TestValidateMetricsPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		path    string
		wantErr bool
	}{
		{path: "/metrics", wantErr: false},
		{path: "/some/nested/path", wantErr: false},
		{path: "/-/metrics", wantErr: false},
		// prefixes of reserved routes that are not the routes themselves are fine
		{path: "/-/healthy-metrics", wantErr: false},
		{path: "/debug/pprofile", wantErr: false},
		{path: "metrics", wantErr: true},
		{path: "", wantErr: true},
		{path: "/", wantErr: true},
		{path: "/metrics/", wantErr: true},
		{path: "/metrics{a}", wantErr: true},
		{path: "/met rics", wantErr: true},
		{path: "/met\trics", wantErr: true},
		// unclean paths would panic the mux registration as unmatchable
		{path: "//metrics", wantErr: true},
		{path: "/foo/../metrics", wantErr: true},
		{path: "/./metrics", wantErr: true},
		// escapes could disguise a collision (this one unescapes to /-/healthy)
		{path: "/-/%68ealthy", wantErr: true},
		// query and fragment characters would register a route that can never
		// be reached the way it reads
		{path: "/metrics?x=1", wantErr: true},
		{path: "/metrics#frag", wantErr: true},
		{path: "/-/healthy", wantErr: true},
		{path: "/-/ready", wantErr: true},
		{path: "/-/gpu-healthy", wantErr: true},
		{path: "/debug/pprof", wantErr: true},
		{path: "/debug/pprof/heap", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			t.Parallel()

			err := validateMetricsPath(tt.path)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

//nolint:funlen // a table of header cases, long but flat
func TestScrapeContext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		header       string
		offset       time.Duration
		wantDeadline bool
		// wantTimeout is the expected remaining time when a deadline is set,
		// asserted loosely to stay clock-safe
		wantTimeout time.Duration
	}{
		{name: "no header means no deadline", header: "", wantDeadline: false},
		{name: "malformed header means no deadline", header: "not-a-number", wantDeadline: false},
		{name: "zero means no deadline", header: "0", wantDeadline: false},
		{name: "negative means no deadline", header: "-5", wantDeadline: false},
		{name: "nan means no deadline", header: "NaN", wantDeadline: false},
		{name: "absurdly large means no deadline", header: "1e30", wantDeadline: false},
		{
			name:         "smaller than the offset means no deadline",
			header:       "0.2",
			offset:       500 * time.Millisecond,
			wantDeadline: false,
		},
		{
			name:         "equal to the offset means no deadline",
			header:       "0.5",
			offset:       500 * time.Millisecond,
			wantDeadline: false,
		},
		{
			name:         "normal value sets a deadline",
			header:       "10",
			offset:       500 * time.Millisecond,
			wantDeadline: true,
			wantTimeout:  9500 * time.Millisecond,
		},
		{
			name:         "fractional value sets a deadline",
			header:       "2.5",
			offset:       500 * time.Millisecond,
			wantDeadline: true,
			wantTimeout:  2 * time.Second,
		},
		{
			name:         "zero offset uses the full advertised timeout",
			header:       "3",
			offset:       0,
			wantDeadline: true,
			wantTimeout:  3 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil)
			if tt.header != "" {
				req.Header.Set(scrapeTimeoutHeader, tt.header)
			}

			start := time.Now()

			ctx, cancel := scrapeContext(req, tt.offset)
			defer cancel()

			deadline, hasDeadline := ctx.Deadline()
			require.Equal(t, tt.wantDeadline, hasDeadline)

			if tt.wantDeadline {
				remaining := time.Until(deadline) + time.Since(start)
				assert.InDelta(t, tt.wantTimeout.Seconds(), remaining.Seconds(), 0.2)
			}
		})
	}
}

//nolint:funlen // table-driven flag matrix
func TestValidateBackendFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		flags   backendFlagSet
		wantErr string
	}{
		{name: "exec defaults", flags: backendFlagSet{backend: backendExec, nvidiaSmiCommand: "nvidia-smi"}},
		{
			name:  "exec with custom command",
			flags: backendFlagSet{backend: backendExec, nvidiaSmiCommand: "sudo nvidia-smi"},
		},
		{name: "nvml defaults", flags: backendFlagSet{backend: backendNVML, nvidiaSmiCommand: "nvidia-smi"}},
		{
			name:  "nvml with pcie throughput",
			flags: backendFlagSet{backend: backendNVML, nvidiaSmiCommand: "nvidia-smi", pcieThroughput: true},
		},
		{
			name: "nvml with compute apps mig",
			flags: backendFlagSet{
				backend: backendNVML, nvidiaSmiCommand: "nvidia-smi",
				computeApps: true, computeAppsMIG: true,
			},
		},
		{
			name: "nvml with graphics apps and mig attribution",
			flags: backendFlagSet{
				backend: backendNVML, nvidiaSmiCommand: "nvidia-smi",
				graphicsApps: true, computeAppsMIG: true,
			},
		},
		{
			name:  "exec with graphics apps",
			flags: backendFlagSet{backend: backendExec, nvidiaSmiCommand: "nvidia-smi", graphicsApps: true},
		},
		{
			name:    "nvml rejects custom command",
			flags:   backendFlagSet{backend: backendNVML, nvidiaSmiCommand: "sudo nvidia-smi"},
			wantErr: "pass --collect.backend=exec",
		},
		{
			name:    "exec rejects pcie throughput",
			flags:   backendFlagSet{backend: backendExec, nvidiaSmiCommand: "nvidia-smi", pcieThroughput: true},
			wantErr: "--collect.pcie-throughput requires --collect.backend=nvml",
		},
		{
			name: "exec with compute apps mig",
			flags: backendFlagSet{
				backend: backendExec, nvidiaSmiCommand: "nvidia-smi",
				computeApps: true, computeAppsMIG: true,
			},
		},
		{
			name: "compute apps mig requires compute apps",
			flags: backendFlagSet{
				backend: backendNVML, nvidiaSmiCommand: "nvidia-smi", computeAppsMIG: true,
			},
			wantErr: "--collect.compute-apps-mig requires --collect.compute-apps",
		},
		{
			name: "compute apps identity on linux exec",
			flags: backendFlagSet{
				backend: backendExec, nvidiaSmiCommand: "nvidia-smi",
				computeApps: true, computeAppsIdentity: true, goos: "linux",
			},
		},
		{
			name: "compute apps identity with graphics apps on linux nvml",
			flags: backendFlagSet{
				backend: backendNVML, nvidiaSmiCommand: "nvidia-smi",
				graphicsApps: true, computeAppsIdentity: true, goos: "linux",
			},
		},
		{
			name: "compute apps identity on non-linux demo",
			flags: backendFlagSet{
				backend: backendDemo, nvidiaSmiCommand: "nvidia-smi",
				computeApps: true, computeAppsIdentity: true, goos: "darwin",
			},
		},
		{
			name: "compute apps identity requires compute or graphics apps",
			flags: backendFlagSet{
				backend: backendExec, nvidiaSmiCommand: "nvidia-smi",
				computeAppsIdentity: true, goos: "linux",
			},
			wantErr: "--collect.compute-apps-identity requires --collect.compute-apps or --collect.graphics-apps",
		},
		{
			name: "compute apps identity rejects custom command",
			flags: backendFlagSet{
				backend: backendExec, nvidiaSmiCommand: "ssh gpu-host nvidia-smi",
				computeApps: true, computeAppsIdentity: true, goos: "linux",
			},
			wantErr: "--collect.compute-apps-identity cannot be combined with --nvidia-smi-command",
		},
		{
			name: "compute apps identity rejects non-linux non-demo",
			flags: backendFlagSet{
				backend: backendExec, nvidiaSmiCommand: "nvidia-smi",
				computeApps: true, computeAppsIdentity: true, goos: "windows",
			},
			wantErr: "--collect.compute-apps-identity requires Linux or --collect.backend=demo",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := validateBackendFlags(testCase.flags)
			if testCase.wantErr == "" {
				assert.NoError(t, err)

				return
			}

			assert.ErrorContains(t, err, testCase.wantErr)
		})
	}
}

type countingFS struct {
	fs.FS

	opens map[string]int
}

func (c *countingFS) Open(name string) (fs.File, error) {
	c.opens[name]++

	//nolint:wrapcheck // test FS wrapper forwarding directly to fstest.MapFS
	return c.FS.Open(name)
}

//nolint:funlen // multi-cycle cgroup enrichment and deduplication assertions
func TestWrapWithProcessIdentity(t *testing.T) {
	t.Parallel()

	cid := "a3b8c9d0e1f2a3b8c9d0e1f2a3b8c9d0e1f2a3b8c9d0e1f2a3b8c9d0e1f2a3b8"

	mapFS := fstest.MapFS{
		"100/cgroup": &fstest.MapFile{
			Data: []byte("0::/system.slice/docker-" + cid + ".scope\n"),
		},
		"200/cgroup": &fstest.MapFile{
			Data: []byte("0::/system.slice/ollama.service\n"),
		},
		"400/cgroup": &fstest.MapFile{
			Data: []byte("0::/system.slice/unrelated-local.service\n"),
		},
	}

	procFS := &countingFS{
		FS:    mapFS,
		opens: make(map[string]int),
	}

	inner := func(context.Context) (collect.Reading, int, error) {
		return collect.Reading{
			Apps: []nvidiasmi.ComputeApp{
				{GPUUUID: "gpu-0", PID: "100", ProcessName: "python"},
				// same PID on a second GPU: must reuse the cached lookup
				{GPUUUID: "gpu-1", PID: "100", ProcessName: "python"},
				// vanished process: missing /proc/<pid>/cgroup leaves both empty
				{GPUUUID: "gpu-0", PID: "300", ProcessName: "python"},
				// container without hostPID: [Not Found] must skip /proc
				{GPUUUID: "gpu-0", PID: "400", ProcessName: "[Not Found]"},
			},
			GraphicsApps: []nvidiasmi.ComputeApp{
				// same PID in graphics list: must reuse the cached lookup
				{GPUUUID: "gpu-0", PID: "100", ProcessName: "python"},
				{GPUUUID: "gpu-0", PID: "200", ProcessName: "ollama"},
			},
		}, 0, nil
	}

	wrapped := wrapWithProcessIdentity(procFS, inner)
	reading, code, err := wrapped(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 0, code)

	assert.Equal(t, cid, reading.Apps[0].ContainerID)
	assert.Empty(t, reading.Apps[0].SystemdUnit)
	assert.Equal(t, cid, reading.Apps[1].ContainerID)
	assert.Empty(t, reading.Apps[2].ContainerID)
	assert.Empty(t, reading.Apps[2].SystemdUnit)
	assert.Empty(t, reading.Apps[3].ContainerID)
	assert.Empty(t, reading.Apps[3].SystemdUnit)

	assert.Equal(t, cid, reading.GraphicsApps[0].ContainerID)
	assert.Empty(t, reading.GraphicsApps[1].ContainerID)
	assert.Equal(t, "ollama.service", reading.GraphicsApps[1].SystemdUnit)

	assert.Equal(t, 1, procFS.opens["100/cgroup"], "PID 100 must be read once across GPUs and app lists")
	assert.Equal(t, 1, procFS.opens["200/cgroup"])
	assert.Equal(t, 1, procFS.opens["300/cgroup"])
	assert.Zero(t, procFS.opens["400/cgroup"], "[Not Found] process must not touch /proc")

	// Next collection cycle must re-read /proc so reused PIDs get fresh identity.
	mapFS["100/cgroup"] = &fstest.MapFile{
		Data: []byte("0::/system.slice/vllm.service\n"),
	}

	reading2, _, err := wrapped(t.Context())
	require.NoError(t, err)
	assert.Empty(t, reading2.Apps[0].ContainerID)
	assert.Equal(t, "vllm.service", reading2.Apps[0].SystemdUnit)
	assert.Equal(t, 2, procFS.opens["100/cgroup"])
}

type fakePeeker struct {
	snapshot collect.Snapshot
}

func (f fakePeeker) Peek() collect.Snapshot {
	return f.snapshot
}

type fakeXIDSource struct {
	counters []collect.XIDCounter
}

func (f fakeXIDSource) XIDCounts() []collect.XIDCounter {
	return f.counters
}

func (f fakeXIDSource) MIGXIDCounts() []collect.MIGXIDCounter {
	return nil
}

func (f fakeXIDSource) XIDWatcherEnabled() bool {
	return true
}

//nolint:funlen // table-driven GPU health evaluation test
func TestGPUHealthHandler(t *testing.T) {
	t.Parallel()

	healthyRow := func(uuid, recovery string) nvidiasmi.Row {
		cells := map[nvidiasmi.QField]nvidiasmi.Cell{
			nvidiasmi.UUIDQField: {RawValue: uuid},
		}
		if recovery != "" {
			cells[nvidiasmi.GPURecoveryActionQField] = nvidiasmi.Cell{RawValue: recovery}
		}

		return nvidiasmi.Row{QFieldToCells: cells}
	}

	tests := []struct {
		name       string
		snapshot   collect.Snapshot
		xids       []collect.XIDCounter
		wantStatus int
		wantBody   string
	}{
		{
			name:       "no collection yet",
			snapshot:   collect.Snapshot{},
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   "no collection has completed yet\n",
		},
		{
			name:       "failed collection",
			snapshot:   collect.Snapshot{Attempted: true, Success: false},
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   "most recent collection failed\n",
		},
		{
			name: "healthy collection with None recovery action and non-fatal XID",
			snapshot: collect.Snapshot{
				Attempted: true,
				Success:   true,
				Table: &nvidiasmi.Table{
					Rows: []nvidiasmi.Row{healthyRow("GPU-u0", "None")},
				},
			},
			xids:       []collect.XIDCounter{{UUID: "u0", XID: 31, Count: 1}},
			wantStatus: http.StatusOK,
			wantBody:   "Nvidia GPU Exporter GPUs are Healthy.\n",
		},
		{
			name: "non-zero gpu_recovery_action",
			snapshot: collect.Snapshot{
				Attempted: true,
				Success:   true,
				Table: &nvidiasmi.Table{
					Rows: []nvidiasmi.Row{healthyRow("GPU-u0", "GPU Reset")},
				},
			},
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   "gpu u0 requires recovery action (GPU Reset)\n",
		},
		{
			name: "missing GPU UUID",
			snapshot: collect.Snapshot{
				Attempted:    true,
				Success:      true,
				MissingUUIDs: []string{"u1"},
				Table: &nvidiasmi.Table{
					Rows: []nvidiasmi.Row{healthyRow("GPU-u0", "None")},
				},
			},
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   "gpu u1 disappeared since startup\n",
		},
		{
			name: "reset-class XID observed",
			snapshot: collect.Snapshot{
				Attempted: true,
				Success:   true,
				Table: &nvidiasmi.Table{
					Rows: []nvidiasmi.Row{healthyRow("GPU-u0", "None")},
				},
			},
			xids:       []collect.XIDCounter{{UUID: "u0", XID: 79, Count: 2}},
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   "gpu u0 observed fatal XID 79 (count 2)\n",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			handler := gpuHealthHandler(fakePeeker{snapshot: testCase.snapshot}, fakeXIDSource{counters: testCase.xids})
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/gpu-healthy", nil)

			handler(rec, req)

			assert.Equal(t, testCase.wantStatus, rec.Code)
			assert.Equal(t, testCase.wantBody, rec.Body.String())
		})
	}
}

func TestBuildQueryFuncRefreshesCudaVersionOnDriverChange(t *testing.T) {
	t.Parallel()

	var (
		driverVer    = "615.71.09"
		cudaVer      = "13.4"
		failVersion  bool
		versionCalls int
	)

	runFunc := func(cmd *exec.Cmd) error {
		if slices.Contains(cmd.Args, "--version") || slices.Contains(cmd.Args, "-q") {
			versionCalls++

			if failVersion {
				return errors.New("transient ssh failure")
			}

			_, _ = fmt.Fprintf(cmd.Stdout, "CUDA UMD version    : %s\n", cudaVer)

			return nil
		}

		_, _ = fmt.Fprintf(cmd.Stdout, "uuid, driver_version\nGPU-abc, %s\n", driverVer)

		return nil
	}

	query := buildQueryFunc(
		collectConfig{backend: backendExec, nvidiaSmiCommand: "nvidia-smi"},
		nvidiasmi.ResolvedFields{Query: []nvidiasmi.QField{nvidiasmi.UUIDQField, driverVersionField}},
		"13.4",
		runFunc,
		slogt.New(t),
	)

	assertCUDA := func(wantCUDA string, wantCalls int) {
		t.Helper()

		reading, code, err := query(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 0, code)
		assert.Equal(t, wantCUDA, reading.Extras.CUDAVersion)
		assert.Equal(t, wantCalls, versionCalls)
	}

	assertCUDA("13.4", 0)
	assertCUDA("13.4", 0)

	driverVer, cudaVer, failVersion = "620.70.06", "13.5", true

	assertCUDA("13.4", 1)

	failVersion = false

	assertCUDA("13.5", 2)
	assertCUDA("13.5", 2)
}

func TestBuildQueryFuncRecoversEmptyStartupCudaVersion(t *testing.T) {
	t.Parallel()

	var versionCalls int

	runFunc := func(cmd *exec.Cmd) error {
		if slices.Contains(cmd.Args, "--version") {
			versionCalls++
			_, _ = fmt.Fprint(cmd.Stdout, "CUDA Version    : 13.5\n")

			return nil
		}

		_, _ = fmt.Fprint(cmd.Stdout, "uuid, driver_version\nGPU-abc, 620.70.06\n")

		return nil
	}

	query := buildQueryFunc(
		collectConfig{backend: backendExec, nvidiaSmiCommand: "nvidia-smi"},
		nvidiasmi.ResolvedFields{Query: []nvidiasmi.QField{nvidiasmi.UUIDQField, driverVersionField}},
		"",
		runFunc,
		slogt.New(t),
	)

	reading, _, err := query(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "13.5", reading.Extras.CUDAVersion)
	assert.Equal(t, 1, versionCalls)

	reading, _, err = query(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "13.5", reading.Extras.CUDAVersion)
	assert.Equal(t, 1, versionCalls)
}

type staticSource struct {
	snap collect.Snapshot
}

func (s staticSource) Latest(context.Context) collect.Snapshot {
	return s.snap
}

func newTestMetricsHandler(
	t *testing.T,
	resolved nvidiasmi.ResolvedFields,
	src collect.Source,
	cached bool,
) http.Handler {
	t.Helper()

	logger := slogt.New(t)
	reg := prometheus.NewRegistry()
	exp := exporter.New(
		t.Context(), exporter.DefaultPrefix, resolved, src,
		exporter.Features{}, nil, exporter.NVMLReturnCodeMetric, logger,
	)

	handler, err := newMetricsHandler(t.Context(), serveMuxConfig{
		metricsPath: "/metrics",
		maxRequests: 16,
		cached:      cached,
	}, reg, exp, logger)
	require.NoError(t, err)

	return handler
}

func scrapeConcurrent(t *testing.T, handler http.Handler, count int) string {
	t.Helper()

	var wg sync.WaitGroup

	bodies := make([]string, count)
	for idx := range bodies {
		wg.Add(1)

		go func(pos int) {
			defer wg.Done()

			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody)
			handler.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusOK, rec.Code)

			bodies[pos] = rec.Body.String()
		}(idx)
	}

	wg.Wait()

	first := filterPrefixLines(bodies[0], "nvidia_smi_")
	for idx := 1; idx < len(bodies); idx++ {
		assert.Equal(t, first, filterPrefixLines(bodies[idx], "nvidia_smi_"))
	}

	return first
}

func TestMetricsHandlerLiveAndCachedEquivalence(t *testing.T) {
	t.Parallel()

	resolved := nvidiasmi.ResolvedFields{
		Query: []nvidiasmi.QField{nvidiasmi.UUIDQField, "temperature.gpu"},
		Returned: map[nvidiasmi.QField]nvidiasmi.RField{
			nvidiasmi.UUIDQField: "uuid",
			"temperature.gpu":    "temperature.gpu",
		},
		Info: []nvidiasmi.InfoField{{QField: nvidiasmi.UUIDQField, Label: "uuid"}},
	}

	uuidCell := nvidiasmi.Cell{QField: nvidiasmi.UUIDQField, RField: "uuid", RawValue: "GPU-1234"}
	tempCell := nvidiasmi.Cell{QField: "temperature.gpu", RField: "temperature.gpu", RawValue: "42"}
	snap := collect.Snapshot{
		Attempted: true, Success: true, Duration: 10 * time.Millisecond, LastSuccess: time.Unix(1700000000, 0),
		Table: &nvidiasmi.Table{
			RFields: []nvidiasmi.RField{"uuid", "temperature.gpu"},
			Rows: []nvidiasmi.Row{{
				Cells: []nvidiasmi.Cell{uuidCell, tempCell},
				QFieldToCells: map[nvidiasmi.QField]nvidiasmi.Cell{
					nvidiasmi.UUIDQField: uuidCell,
					"temperature.gpu":    tempCell,
				},
			}},
		},
	}

	liveOut := scrapeConcurrent(t, newTestMetricsHandler(t, resolved, staticSource{snap: snap}, false), 8)
	cachedOut := scrapeConcurrent(t, newTestMetricsHandler(t, resolved, staticSource{snap: snap}, true), 8)

	require.NotEmpty(t, liveOut)
	assert.Equal(t, liveOut, cachedOut)
}

type ctxKey string

type recordingSource struct {
	mu   sync.Mutex
	seen []string
	snap collect.Snapshot
}

func (s *recordingSource) Latest(ctx context.Context) collect.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	if val, ok := ctx.Value(ctxKey("req")).(string); ok {
		s.seen = append(s.seen, val)
	}

	return s.snap
}

func TestLiveScrapeSlotPropagatesPerRequestContext(t *testing.T) {
	t.Parallel()

	resolved := nvidiasmi.ResolvedFields{
		Query:    []nvidiasmi.QField{nvidiasmi.UUIDQField},
		Returned: map[nvidiasmi.QField]nvidiasmi.RField{nvidiasmi.UUIDQField: "uuid"},
		Info:     []nvidiasmi.InfoField{{QField: nvidiasmi.UUIDQField, Label: "uuid"}},
	}

	src := &recordingSource{snap: collect.Snapshot{Attempted: true, Success: true}}
	handler := newTestMetricsHandler(t, resolved, src, false)

	// Two sequential scrapes deterministically reuse the warmed slot and must
	// each deliver their own request context to Latest.
	for _, id := range []string{"req-1", "req-2"} {
		ctx := context.WithValue(t.Context(), ctxKey("req"), id)
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", http.NoBody)
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
	}

	assert.Equal(t, []string{"req-1", "req-2"}, src.seen)
}

func TestDefaultBackendMatchesNVMLAvailability(t *testing.T) {
	t.Parallel()

	want := backendExec
	if nvmlnative.Available {
		want = backendNVML
	}

	assert.Equal(t, want, defaultBackend())

	var buf strings.Builder

	err := Run(t.Context(), []string{"--help"}, Options{
		UsageWriter: &buf,
		Terminate:   func(int) {},
	})
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "--collect.backend="+want)
}

func filterPrefixLines(body, prefix string) string {
	var out []string

	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, prefix) {
			out = append(out, line)
		}
	}

	return strings.Join(out, "\n")
}

//nolint:funlen // table-driven flag validation cases
func TestValidateBackendFlagsSlurmJobsDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		flags   backendFlagSet
		wantErr string
	}{
		{
			name: "linux nvml allowed",
			flags: backendFlagSet{
				backend:          backendNVML,
				nvidiaSmiCommand: nvidiasmi.DefaultCommand,
				slurmJobsDir:     "/run/nvidia_gpu_exporter/slurm",
				goos:             "linux",
			},
		},
		{
			name: "linux default exec allowed",
			flags: backendFlagSet{
				backend:          backendExec,
				nvidiaSmiCommand: nvidiasmi.DefaultCommand,
				slurmJobsDir:     "/run/nvidia_gpu_exporter/slurm",
				goos:             "linux",
			},
		},
		{
			name: "darwin demo allowed",
			flags: backendFlagSet{
				backend:          backendDemo,
				nvidiaSmiCommand: nvidiasmi.DefaultCommand,
				slurmJobsDir:     "/tmp/slurm",
				goos:             "darwin",
			},
		},
		{
			name: "custom nvidia-smi-command rejected",
			flags: backendFlagSet{
				backend:          backendExec,
				nvidiaSmiCommand: "ssh gpu-host nvidia-smi",
				slurmJobsDir:     "/run/nvidia_gpu_exporter/slurm",
				goos:             "linux",
			},
			wantErr: "--collect.slurm-jobs-dir cannot be combined with --nvidia-smi-command",
		},
		{
			name: "windows nvml rejected",
			flags: backendFlagSet{
				backend:          backendNVML,
				nvidiaSmiCommand: nvidiasmi.DefaultCommand,
				slurmJobsDir:     "/run/nvidia_gpu_exporter/slurm",
				goos:             "windows",
			},
			wantErr: "--collect.slurm-jobs-dir requires Linux or --collect.backend=demo",
		},
		{
			name: "darwin exec rejected",
			flags: backendFlagSet{
				backend:          backendExec,
				nvidiaSmiCommand: nvidiasmi.DefaultCommand,
				slurmJobsDir:     "/run/nvidia_gpu_exporter/slurm",
				goos:             "darwin",
			},
			wantErr: "--collect.slurm-jobs-dir requires Linux or --collect.backend=demo",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := validateBackendFlags(testCase.flags)
			if testCase.wantErr != "" {
				require.ErrorContains(t, err, testCase.wantErr)

				return
			}

			require.NoError(t, err)
		})
	}
}

func TestValidateScrapeStdoutFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		scrapeStdout   bool
		interval       time.Duration
		windowsService bool
		wantErr        string
	}{
		{name: "disabled with interval and service", interval: 5 * time.Second, windowsService: true},
		{name: "enabled defaults", scrapeStdout: true},
		{
			name:         "enabled rejects positive interval",
			scrapeStdout: true,
			interval:     5 * time.Second,
			wantErr:      "--scrape.stdout cannot be combined with --collect.interval",
		},
		{
			name:           "enabled rejects windows service",
			scrapeStdout:   true,
			windowsService: true,
			wantErr:        "--scrape.stdout cannot be used when running as a Windows service",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := validateScrapeStdoutFlags(testCase.scrapeStdout, testCase.interval, testCase.windowsService)
			if testCase.wantErr != "" {
				require.ErrorContains(t, err, testCase.wantErr)

				return
			}

			require.NoError(t, err)
		})
	}
}

type failingWriter struct {
	err error
}

func (f failingWriter) Write(_ []byte) (int, error) {
	return 0, f.err
}

func TestRunScrapeStdoutFlags(t *testing.T) {
	t.Parallel()

	t.Run("rejects interval", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer

		err := Run(t.Context(), []string{
			"--log.level=error",
			"--collect.backend=demo",
			"--collect.interval=5s",
			"--scrape.stdout",
		}, Options{Stdout: &buf})
		require.ErrorContains(t, err, "--scrape.stdout cannot be combined with --collect.interval")
		assert.Empty(t, buf.String())
	})

	t.Run("rejects windows service", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer

		err := Run(t.Context(), []string{
			"--log.level=error",
			"--collect.backend=demo",
			"--scrape.stdout",
		}, Options{Stdout: &buf, WindowsService: true})
		require.ErrorContains(t, err, "--scrape.stdout cannot be used when running as a Windows service")
		assert.Empty(t, buf.String())
	})

	t.Run("accepts web flags, zero interval, and shutdown-on-error", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer

		err := Run(t.Context(), []string{
			"--log.level=error",
			"--collect.backend=demo",
			"--collect.interval=0",
			"--web.listen-address=127.0.0.1:9999",
			// Reserved daemon route: passes in stdout mode because web flags
			// are ignored and no HTTP routes are registered.
			"--web.telemetry-path=/-/healthy",
			"--shutdown-on-error",
			"--scrape.stdout",
		}, Options{Stdout: &buf})
		require.NoError(t, err)
		assert.Contains(t, buf.String(), "nvidia_smi_gpu_info")
	})
}

func TestRunScrapeStdoutErrors(t *testing.T) {
	t.Parallel()

	t.Run("cancelled context writes nothing", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		var buf bytes.Buffer

		err := Run(ctx, []string{
			"--log.level=error",
			"--collect.backend=demo",
			"--scrape.stdout",
		}, Options{Stdout: &buf})
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, buf.String())
	})

	t.Run("write error is returned", func(t *testing.T) {
		t.Parallel()

		writeErr := errors.New("broken pipe")

		err := Run(t.Context(), []string{
			"--log.level=error",
			"--collect.backend=demo",
			"--scrape.stdout",
		}, Options{Stdout: failingWriter{err: writeErr}})
		require.ErrorIs(t, err, writeErr)
	})
}
