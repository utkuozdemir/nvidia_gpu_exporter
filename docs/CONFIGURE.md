# Configuration

The exporter is configured with command line flags only. This page lists them and explains the ones that need more than their help text.

- [Command line reference](#command-line-reference)
- [TLS, authentication and FIPS 140-3](#tls-authentication-and-fips-140-3)
- [Native NVML backend](#native-nvml-backend)
- [Per-process GPU metrics](#per-process-gpu-metrics)
- [Slurm job attribution](#slurm-job-attribution)
- [Background collection](#background-collection)
- [One-shot stdout mode](#one-shot-stdout-mode)
- [Collection timeout](#collection-timeout)
- [Scrape concurrency](#scrape-concurrency)
- [Health endpoints](#health-endpoints)
- [Excluding query fields](#excluding-query-fields)
- [Custom nvidia-smi command](#custom-nvidia-smi-command)
- [Remote scraping](#remote-scraping)
- [Demo mode](#demo-mode)

## Command line reference

This is the output of `nvidia_gpu_exporter --help`:

```text
usage: nvidia_gpu_exporter [<flags>]


Flags:
  -h, --[no-]help                Show context-sensitive help (also try
                                 --help-long and --help-man).
      --[no-]web.systemd-socket  Use systemd socket activation listeners instead
                                 of port listeners (Linux only).
      --web.listen-address=:9835 ...  
                                 Addresses on which to expose metrics and web
                                 interface. Repeatable for multiple addresses.
                                 Examples: `:9100` or `[::1]:9100` for http,
                                 `vsock://:9100` for vsock
      --web.config.file=""       Path to configuration file that can
                                 enable TLS or authentication. See:
                                 https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md
      --web.network="tcp"        Network type. Valid values are tcp4, tcp6 or
                                 tcp (for listening on both stacks).
      --web.read-timeout=10s     Maximum duration before timing out read of the
                                 request.
      --web.read-header-timeout=10s  
                                 Maximum duration before timing out read of the
                                 request headers.
      --web.write-timeout=15s    Maximum duration before timing out write of the
                                 response.
      --web.idle-timeout=60s     Maximum amount of time to wait for the next
                                 request when keep-alive is enabled.
      --web.telemetry-path="/metrics"  
                                 Path under which to expose metrics.
      --web.max-requests=40      Maximum number of concurrent scrapes of the
                                 metrics endpoint. Requests beyond the limit
                                 are answered with a 503 immediately instead
                                 of queueing up behind a slow collection.
                                 0 disables the limit.
      --web.timeout-offset=500ms  
                                 Offset subtracted from the scrape
                                 timeout Prometheus advertises in the
                                 X-Prometheus-Scrape-Timeout-Seconds header,
                                 leaving time for the response to reach
                                 Prometheus. The advertised timeout minus
                                 this offset bounds each scrape's collection,
                                 on top of --collect.timeout.
      --nvidia-smi-command="nvidia-smi"  
                                 Path or command to be used for the nvidia-smi
                                 executable. Multiple words run the first as the
                                 executable with the rest as its arguments (e.g.
                                 `sudo nvidia-smi` or an ssh wrapper).
                                 A path containing spaces must be quoted,
                                 and the quotes must be part of this value
                                 itself, not consumed by the shell you set the
                                 flag from: --nvidia-smi-command '"C:\Program
                                 Files\...\nvidia-smi.exe"'.
      --query-field-names="AUTO"  
                                 Comma-separated list of the query fields.
                                 You can find out possible fields by running
                                 `nvidia-smi --help-query-gpu`. The value `AUTO`
                                 will automatically detect the fields to query.
      --query-field-names-exclude=""  
                                 Comma-separated list of query fields to
                                 exclude from being queried. Names match
                                 literally, with `*` as a wildcard for
                                 any sequence of characters (for example
                                 `remapped_rows.histogram.*`). Useful to drop
                                 fields that are slow or unsupported on a given
                                 setup.
      --collect.backend=nvml     How to collect GPU metrics. `nvml` reads the
                                 driver library (libnvidia-ml.so.1 on Linux,
                                 nvml.dll on Windows) directly without
                                 nvidia-smi, exposing the core metrics plus
                                 NVML-only extras (see the docs). It is the
                                 default on Linux and Windows. `exec` runs
                                 nvidia-smi (the default on macOS and in the
                                 Linux `-static` build). `demo` serves synthetic
                                 data mimicking the nvml surface, with no GPU or
                                 driver needed, on any platform.
      --collect.interval=0       Interval at which the collection runs in the
                                 background, with scrapes serving the most
                                 recent result. When 0, the collection runs
                                 synchronously on each scrape instead.
      --collect.timeout=10s      Maximum duration a single collection cycle may
                                 take, including all the work within it (e.g.
                                 the nvidia-smi runs) and the runs at startup.
                                 0 disables the bound.
      --[no-]collect.compute-apps  
                                 Also export per-process GPU metrics (from
                                 `nvidia-smi -q -d PIDS` and `nvidia-smi pmon
                                 -c 1` in exec mode, or the compute and MPS NVML
                                 calls in nvml mode). When the exporter runs in
                                 a container, seeing other workloads' processes
                                 requires sharing the host PID namespace
                                 (hostPID in Kubernetes, --pid=host in Docker).
      --[no-]collect.graphics-apps  
                                 Also export per-process metrics for graphics
                                 contexts on a GPU. When the exporter runs in a
                                 container, seeing other workloads' processes
                                 requires sharing the host PID namespace
                                 (hostPID in Kubernetes, --pid=host in Docker).
      --demo-config=""           Path to the demo backend's config file (the
                                 fake-nvidia-smi YAML plus an extras block, see
                                 the docs). Only with --collect.backend=demo,
                                 the built-in demo setup is used when unset.
      --[no-]collect.compute-apps-mig  
                                 Add MIG attribution labels (gpu_instance_id,
                                 compute_instance_id) to the per-process
                                 metrics (requires --collect.compute-apps or
                                 --collect.graphics-apps). Opt-in because it
                                 changes the label set of the per-process
                                 series.
      --[no-]collect.compute-apps-identity  
                                 Add workload identity labels (container_id,
                                 systemd_unit) from /proc/<pid>/cgroup
                                 to the per-process metrics
                                 (requires --collect.compute-apps or
                                 --collect.graphics-apps, and Linux or the demo
                                 backend). Opt-in because it changes the label
                                 set of the per-process series.
      --collect.slurm-jobs-dir=""  
                                 Directory containing per-job Slurm GPU
                                 allocation files (<job_id>.job) written by
                                 Slurm prolog/epilog scripts. Enables the
                                 nvidia_smi_slurm_job_info metric when set
                                 (requires Linux or --collect.backend=demo,
                                 and cannot be combined with a custom
                                 --nvidia-smi-command).
      --[no-]collect.pcie-throughput  
                                 Also export the PCIe TX/RX throughput per
                                 GPU on GPUs without whole-GPU GPM (requires
                                 --collect.backend=nvml, the demo backend and
                                 Hopper or newer non-MIG GPUs with GPM serve the
                                 family regardless). Each direction is sampled
                                 over a separate 20ms driver counter window,
                                 adding roughly 40ms per GPU to every collection
                                 cycle (~320ms on an 8-GPU node). Pairing
                                 it with --collect.interval keeps scrapes
                                 unaffected.
      --[no-]shutdown-on-error   Shut down the exporter if there is a fatal
                                 collection error (a failing nvidia-smi run,
                                 or a lost GPU/driver in nvml mode). When false,
                                 the exporter logs the error and exports it as a
                                 metric without crashing.
      --[no-]web.enable-pprof    Enable pprof endpoints for profiling under
                                 /debug/pprof/. Only enable this on a trusted
                                 network, as it exposes runtime internals.
      --[no-]scrape.stdout       Collect metrics once, write them to stdout
                                 in Prometheus text format, and exit without
                                 starting an HTTP server. Logs go to stderr.
                                 Web flags and --shutdown-on-error are ignored,
                                 and --collect.interval must be 0. On the nvml
                                 backend, XID events are not collected. On the
                                 nvml and demo backends, GPM metrics (which need
                                 two samples) are absent.
      --[no-]healthcheck         Probe /-/healthy on the running exporter's
                                 --web.listen-address and exit 0 on HTTP
                                 200 or non-zero otherwise. Uses HTTPS
                                 when --web.config.file enables TLS (pass
                                 --healthcheck.insecure-skip-verify for
                                 self-signed certs or images without root CAs),
                                 and ignores unrelated flags.
      --healthcheck.timeout=5s   Maximum duration for the --healthcheck HTTP
                                 probe to /-/healthy.
      --[no-]healthcheck.insecure-skip-verify  
                                 Skip TLS certificate verification during
                                 --healthcheck HTTPS probes. Needed for
                                 self-signed certificates, certificates without
                                 a loopback SAN, or the distroless nossl
                                 container image (which carries no root CA
                                 bundle).
      --log.level=info           Only log messages with the given severity or
                                 above. One of: [debug, info, warn, error]
      --log.format=logfmt        Output format of log messages. One of: [logfmt,
                                 json]
      --[no-]version             Show application version.
```

## TLS, authentication and FIPS 140-3

`--web.config.file` enables HTTPS, client certificate authentication (mutual TLS) and HTTP basic authentication on the metrics and health endpoints. The file format is the [Prometheus exporter-toolkit web configuration](https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md).

Release binaries run in Go's FIPS 140-3 mode by default. They are built with `GOFIPS140=v1.0.0`, which links the Go Cryptographic Module v1.0.0 ([CMVP certificate #5247](https://csrc.nist.gov/projects/cryptographic-module-validation-program/certificate/5247)) and sets `DefaultGODEBUG=fips140=on`. With TLS enabled, the server accepts only [Go's FIPS-approved algorithms](https://go.dev/doc/security/fips140):

- TLS 1.2 and 1.3. TLS 1.2 also requires Extended Master Secret.
- Key exchange with ECDHE on `P-256`, `P-384` or `P-521`, or ML-KEM hybrids such as `X25519MLKEM768`. Plain `X25519` is refused.
- `AES-GCM` ciphers. `ChaCha20-Poly1305` is refused.
- RSA certificate keys of at least 2048 bits.

If a client needs one of the refused options, set `GODEBUG=fips140=off` in the exporter's environment.

Basic auth passwords are hashed with `bcrypt`, which is outside the FIPS module. Where strict FIPS compliance is required, authenticate scrapers with client certificates (`client_auth_type: RequireAndVerifyClientCert`) instead.

## Native NVML backend

`--collect.backend=nvml` is the default backend on Linux (cgo builds, container images, `deb`/`rpm`, and main archives) and Windows. It reads GPU metrics directly from the driver library (`libnvidia-ml.so.1` on Linux, `nvml.dll` on Windows) without spawning `nvidia-smi`.

For every metric both `nvml` and `exec` serve, the exported series shares the same metric name, base unit, label set and enum mapping, while each backend preserves the precision and availability its source offers. On top of that shared surface, `nvml` exports families that only the driver library provides (documented in [METRICS.md](METRICS.md)).

The `nvidia_smi_*` metric prefix is used by both backends. It refers to the metric schema, not the collection mechanism.

```bash
# Default on Linux and Windows (no flag needed):
nvidia_gpu_exporter

# Switch back to the nvidia-smi subprocess backend:
nvidia_gpu_exporter --collect.backend=exec
```

On macOS and in the Linux `-static` release archive (built with `CGO_ENABLED=0`), `exec` is the default backend and `nvml` is not compiled in.

What each backend supports (`demo` serves synthetic data, see [DEMO.md](DEMO.md)):

| Capability | nvml (default on Linux/Windows) | exec | demo |
| --- | --- | --- | --- |
| Query-field metrics (shared schema: names, units, labels, enum mappings) | yes | yes | synthetic |
| `gpu_info` with the `cuda_version` label | yes | yes | yes |
| Per-process compute and MPS metrics (`--collect.compute-apps`) | yes | yes | yes |
| Per-process engine utilization (`*_app_*_utilization_ratio`) | yes | yes | yes |
| Graphics per-process metrics (`--collect.graphics-apps`) | yes | yes | yes |
| Per-process MIG attribution (`--collect.compute-apps-mig`) | yes | yes | yes |
| Per-process workload identity (`--collect.compute-apps-identity`) | Linux | Linux | yes |
| Slurm job attribution (`--collect.slurm-jobs-dir`) | Linux | Linux (whole-GPU) | yes |
| Per-fan speeds and RPM (`fan_speed_current_ratio`, `fan_speed_target_ratio`, `fan_speed_rpm`) | yes | no | yes |
| BAR1 aperture memory (`bar1_memory_*_bytes`) | yes | no | yes |
| Thermal thresholds (`temperature_threshold_*_celsius`) and power source (`power_source`) | yes | no | yes |
| Total energy counter (`energy_joules_total`) | yes | no | yes |
| PCIe throughput (default on non-MIG GPM GPUs, `--collect.pcie-throughput` elsewhere) | yes | no | always on |
| PCIe replay counters (`pcie_replays_total`, `pcie_replay_rollovers_total`) | yes | no | yes |
| Aggregate NVLink counters (`nvlink_tx_bytes_total`, `nvlink_rx_bytes_total`) | yes | no | yes |
| Whole-GPU GPM activity ratios (`*_activity_ratio`, `sm_occupancy_ratio`, `dram_bandwidth_utilization_ratio`) | yes | no | yes |
| Per-MIG-instance metrics (`mig_info`, `mig_memory_*`, `mig_*_ratio`) | yes | no | yes |
| Hypervisor-host vGPU metrics (`vgpu_info`, `vgpu_memory_*`, `vgpu_licensed`, `vgpu_utilization_*`, `vgpu_instances`) | Linux | no | yes |
| XID and MIG XID error counters and watcher status (`xid_errors_total`, `mig_xid_errors_total`, `xid_watcher_enabled`) | yes | no | yes |
| Collection status metric | `nvml_return_code` | `command_exit_code` | `nvml_return_code` |
| Custom command, remote scraping (`--nvidia-smi-command`, ssh, sudo) | no | yes | no |
| Subprocess isolation against a stuck driver call | no | yes | n/a |
| Brand-new driver fields before the catalog catches up (`AUTO`) | no | yes | no |

Why use `nvml`:

- It needs no `nvidia-smi` binary, and spawns no subprocess per collection cycle.
- It exports the driver-only metric families above.
- Collection status is reported as `nvidia_smi_nvml_return_code` (`0` on success, `-1` when timed out, rejected behind a stuck collection, or when zero GPUs are visible).

When to use `exec` instead:

- You want the zero-cgo static Linux binary, or you run on a non-glibc Linux distribution, macOS, or an older Windows driver that keeps `nvml.dll` outside `System32`.
- You use `--nvidia-smi-command` for remote scraping over `ssh` or a `sudo` wrapper.
- You want subprocess isolation so a stuck driver call can be killed by `--collect.timeout`, whereas an in-process NVML call can remain blocked in a background goroutine after the scrape times out.
- You need a brand-new field added by a recent driver that is not yet in the compiled NVML catalog.

Other notes on `nvml`:

- On non-MIG Hopper and newer GPUs where GPM is supported, `nvidia_smi_pcie_throughput_{tx,rx}_bytes_per_second` is exported by default from the cross-cycle GPM sample without blocking. `--collect.pcie-throughput` enables the fallback `GetPcieThroughput` path on GPUs without whole-GPU GPM (pre-Hopper or MIG-enabled GPUs), where TX and RX are sampled over two consecutive 20ms counter windows, adding roughly 40ms per GPU to each collection cycle (about 320ms on an 8-GPU node). Pairing `--collect.pcie-throughput` with `--collect.interval` keeps scrapes unaffected on GPUs that use the 20ms counter path.
- On Windows under the WDDM driver model, NVML event registration returns `ERROR_NOT_SUPPORTED`. The exporter sets `nvidia_smi_xid_watcher_enabled` to `0`, logs a warning at startup, and serves all other families normally.
- The `nvml` backend switches from `clocks_throttle_reasons_*` to `clocks_event_reasons_*` at driver 535 to match `nvidia-smi`.
- On a Linux hypervisor host, GPUs in host vGPU mode automatically export per-vGPU metrics and `nvidia_smi_vgpu_instances` (see [METRICS.md](METRICS.md#vgpu-instances-on-hypervisor-hosts)). Other GPUs make no extra driver calls for them.
- Passing `--collect.backend=nvml` to a static Linux or macOS binary, or combining a backend with a flag or query field it does not support (such as `--nvidia-smi-command` on `nvml`), fails at startup.

## Per-process GPU metrics

Per-process collection (`--collect.compute-apps`, `--collect.graphics-apps`) and its optional identity and MIG labels (`--collect.compute-apps-identity`, `--collect.compute-apps-mig`) are opt-in. See [WORKLOAD_ATTRIBUTION.md](WORKLOAD_ATTRIBUTION.md) for host PID requirements, operational caveats, exported metrics, Kubernetes `kube-state-metrics` PromQL joins, and `vLLM` correlation.

## Slurm job attribution

On Linux HPC nodes running Slurm, `--collect.slurm-jobs-dir` reads per-job GPU allocation files written by Slurm Prolog and Epilog hooks and exports `nvidia_smi_slurm_job_info`. See [SLURM.md](SLURM.md) for the hook scripts, `slurm.conf` setup, container mount options, and PromQL join queries.

## Background collection

By default (`--collect.interval=0`), the exporter collects once per scrape, and concurrent scrapes share the in-flight collection.

Setting `--collect.interval` runs collection on a background timer instead, and scrapes serve the latest snapshot immediately without waiting:

```bash
nvidia_gpu_exporter --collect.interval 15s
```

Keep in mind:

- A served reading can be up to one interval plus the collection duration old. Use `nvidia_smi_last_collect_success_timestamp_seconds` to check snapshot age.
- A staleness alert should allow a few intervals plus `--collect.timeout` (for example `3 * 15s + 10s = 55s`) so a single failed cycle does not page:

  ```text
  time() - nvidia_smi_last_collect_success_timestamp_seconds > 55
    or nvidia_smi_last_collect_success == 0
  ```

- A scrape arriving before the first background collection finishes is answered immediately with `nvidia_smi_last_collect_success 0` and no GPU series.
- When a background run fails, GPU series are omitted until the next successful run rather than serving stale readings.

## One-shot stdout mode

`--scrape.stdout` runs a single collection, writes the metrics to `stdout` in Prometheus text format, and exits without starting an HTTP server. Logs always go to `stderr`.

```bash
# Quick local or container smoke test
nvidia_gpu_exporter --scrape.stdout

# Inspect synthetic metrics without a GPU
nvidia_gpu_exporter --collect.backend=demo --scrape.stdout
```

Keep in mind:

- Output contains `nvidia_smi_*` and `nvidia_gpu_exporter_build_info` only. `go_*`, `process_*`, and `promhttp_*` are omitted so that the output can be passed directly to `node_exporter`'s textfile collector without colliding with `node_exporter`'s own Go and process metrics.
- The exit code is `0` when the primary GPU collection succeeds, including when optional per-process, Slurm, or NVML extra families fail softly. It is non-zero when startup or the primary collection fails. When a collection runs and fails, its health metrics (`nvidia_smi_last_collect_success 0`, `nvidia_smi_failed_scrapes_total 1`, and the exit or NVML return code) are still written to `stdout` before exiting.
- `--web.*` flags and `--shutdown-on-error` are ignored, so you can append `--scrape.stdout` to an existing daemon command line for debugging. `--collect.interval` must be `0`, and `--scrape.stdout` is rejected when running as a Windows service.
- On the `nvml` backend, the XID event watcher is not started, so XID metrics are omitted. On the `nvml` and `demo` backends, GPM-based metrics (whole-GPU and MIG utilization ratios, C2C throughput, and default Hopper+ whole-GPU and MIG PCIe throughput) are absent because GPM needs two samples across scrapes. Pass `--collect.pcie-throughput` to read PCIe throughput from the direct NVML counter path on a single run.
- To publish metrics to `node_exporter`'s textfile collector atomically, write to a per-run temporary file in the same directory that does not end in `.prom`, make it readable by `node_exporter`, and rename it on success. Remove both the temporary file and the `.prom` file on failure so that stale healthy readings are not served (alert on `absent(nvidia_smi_last_collect_success)`):

  ```bash
  dir=/var/lib/node_exporter/textfile_collector
  tmp=$(mktemp "$dir/.nvidia_gpu.XXXXXX")
  if nvidia_gpu_exporter --scrape.stdout > "$tmp"; then
    chmod 0644 "$tmp"
    mv "$tmp" "$dir/nvidia_gpu.prom"
  else
    rm -f "$tmp" "$dir/nvidia_gpu.prom"
  fi
  ```

  To keep the previous file during a transient failure instead, drop `"$dir/nvidia_gpu.prom"` from the `rm` line and alert on staleness with `node_textfile_mtime_seconds`.

## Collection timeout

Every collection cycle, including startup discovery, is bounded by `--collect.timeout` (default `10s`, `0` disables the bound). A cycle that exceeds the timeout is recorded as a failed collection (`nvidia_smi_last_collect_success 0`) instead of hanging scrapes or startup. On the `exec` backend, a timed-out subprocess is killed on a best-effort basis, and with a wrapper command in `--nvidia-smi-command` (such as `ssh`), only the local wrapper process itself is signalled.

In synchronous mode (`--collect.interval=0`), a scrape's collection is also bounded by the scrape timeout Prometheus advertises in `X-Prometheus-Scrape-Timeout-Seconds` (minus `--web.timeout-offset`) and by the HTTP connection lifetime. If you raise `--collect.timeout`, keep it below `--web.write-timeout`.

## Scrape concurrency

The metrics endpoint serves at most `--web.max-requests` concurrent scrapes (default `40`, `0` disables the limit). Requests beyond the limit receive `503 Service Unavailable` immediately so scrapes cannot pile up behind a slow collection.

## Health endpoints

`/-/healthy` and `/-/ready` answer `200 OK` as long as the HTTP server is up. They do not depend on collection success, so a node with a failing GPU or driver stays scrapeable and its failure metrics remain visible to Prometheus. The Helm chart's liveness and readiness probes use these endpoints.

`/-/gpu-healthy` inspects the latest cached collection snapshot without triggering a new collection. It answers `200 OK` when all observed GPUs are healthy, or `503 Service Unavailable` with one plain-text line per failing condition when:

- no collection has completed yet, or the most recent collection failed
- `nvidia_smi_gpu_recovery_action > 0` on any GPU
- any GPU UUID seen in an earlier successful collection is missing from the latest snapshot (such as a GPU that fell off the bus)
- a reset/reboot-class XID (`48`, `62`, `64`, `74`, `79`, `95`, `119` or `120`) has been observed since startup (`nvml` and `demo` backends)

In synchronous mode (`--collect.interval=0`), collections only run when `/metrics` is scraped, so `/-/gpu-healthy` answers `503` until the first scrape. Pair it with `--collect.interval` when polling `/-/gpu-healthy` independently of Prometheus scrapes.

Use `/-/gpu-healthy` for external node health checks (such as Kubernetes Node Problem Detector), and never set it as the exporter container's own liveness or readiness probe.

### Container health probe

Because the container image is distroless and ships without `curl`, `wget`, or a shell, pass `--healthcheck` to probe `/-/healthy` from inside the container:

```bash
nvidia_gpu_exporter --healthcheck
```

It requests `/-/healthy` on the first address in `--web.listen-address` (mapping empty, `0.0.0.0`, and `::` hosts to loopback using `--web.network`) with `--healthcheck.timeout` (default `5s`), and exits `0` on HTTP `200` or non-zero otherwise. When `--web.config.file` enables TLS, the probe switches to HTTPS and verifies certificates by default, and `--healthcheck.insecure-skip-verify` skips verification for self-signed certificates, certificates without a loopback SAN, or the distroless `nossl` container image (which carries no root CA bundle). It ignores unrelated flags so it can be appended to an existing command line, and does not authenticate against `basic_auth_users` or mandatory client certificates (mTLS).

## Excluding query fields

By default (`--query-field-names=AUTO`), the exporter queries every available field. Use `--query-field-names-exclude` to skip specific fields (literal match, with `*` as a wildcard):

```bash
# Skip remapped_rows.histogram.* fields, which trigger kernel warnings in some vGPU guests
nvidia_gpu_exporter --query-field-names-exclude "remapped_rows.histogram.*"

# Exclude multiple specific fields
nvidia_gpu_exporter --query-field-names-exclude "inforom.checksum_validation,fan.speed"
```

Identity fields backing `nvidia_smi_gpu_info` (`uuid`, `name`) cannot be excluded.

## Custom nvidia-smi command

With `--collect.backend=exec`, `--nvidia-smi-command` sets the executable path and optional arguments (for example `sudo nvidia-smi` or an `ssh` wrapper). If a path contains spaces, quote it so the quotes reach the exporter as part of the flag value:

```bash
# Windows, nvidia-smi not on PATH
nvidia_gpu_exporter --collect.backend=exec --nvidia-smi-command '"C:\Program Files\NVIDIA Corporation\NVSMI\nvidia-smi.exe"'

# Wrapper plus a quoted path
nvidia_gpu_exporter --collect.backend=exec --nvidia-smi-command 'sudo "/opt/my tools/nvidia-smi"'
```

Where no shell strips outer quotes (a Windows service or a systemd unit), a single layer of quotes is enough.

## Remote scraping

With `--collect.backend=exec`, the exporter can scrape a remote GPU host over SSH:

```bash
nvidia_gpu_exporter --collect.backend=exec --nvidia-smi-command "ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null SSH_USER@SSH_HOST nvidia-smi"
```

This requires a binary install or a custom container image that includes `ssh`, since the distroless exporter image contains only the exporter binary (see [INSTALL.md](INSTALL.md#no-shell-in-the-image)).

## Demo mode

`--collect.backend=demo` serves synthetic data matching the `nvml` backend's metric surface with no GPU, driver or Linux required. Pass `--demo-config` to customize the simulated GPUs, MIG slices, vGPUs, and XID events. See [DEMO.md](DEMO.md) for the config reference and differences from the real `nvml` backend.
