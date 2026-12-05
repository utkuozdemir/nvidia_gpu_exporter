# Configuration

The exporter is configured with command line flags only. This page lists them and explains the ones that need more than their help text.

- [Command line reference](#command-line-reference)
- [TLS, authentication and FIPS 140-3](#tls-authentication-and-fips-140-3)
- [Native NVML backend](#native-nvml-backend)
- [Per-process GPU metrics](#per-process-gpu-metrics)
  - [Workload attribution](#workload-attribution)
- [Slurm job attribution](#slurm-job-attribution)
- [Background collection](#background-collection)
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

What each backend supports (`demo` serves synthetic data, see [Demo mode](#demo-mode)):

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

`--collect.compute-apps` exports one set of metrics per process holding a compute or CUDA MPS context on a GPU (`nvml` reads `GetComputeRunningProcesses` and `GetMPSComputeRunningProcesses`, while `exec` reads `nvidia-smi -q -d PIDS` and `nvidia-smi pmon -c 1`):

```text
nvidia_smi_compute_app_info{uuid="...",pid="1234",process_name="/usr/bin/python3"} 1
nvidia_smi_compute_app_used_memory_bytes{uuid="...",pid="1234",process_name="/usr/bin/python3"} 2.690646016e+09
nvidia_smi_compute_apps{uuid="..."} 3
nvidia_smi_compute_apps_last_collect_success 1
```

`nvidia_smi_compute_apps` reports `0` for an idle GPU. When the per-process query fails, all per-process series are omitted and `nvidia_smi_compute_apps_last_collect_success` reads `0`, so a failed query never looks like an idle GPU.

`--collect.graphics-apps` exports the matching `nvidia_smi_graphics_app_*` and `nvidia_smi_graphics_apps*` families for processes holding a graphics context (Xorg, Wayland compositors, games, 3D rendering) across `nvml`, `exec` and `demo`.

Operational details:

- **Container PID visibility**: Process visibility follows the PID namespace. Run the container with `--pid=host` (Docker) or `hostPID: true` (Kubernetes) to see processes from other containers and pods. A host that mounts `/proc` with `hidepid` hides other users' process names from the exporter's non-root uid.
- **Windows WDDM**: The driver does not report per-process memory in WDDM mode, so `used_memory_bytes` is omitted while `compute_app_info` and `compute_apps` still work.
- **MIG container permissions**: A containerized exporter on a MIG-enabled GPU needs privileged mode, `NVIDIA_MIG_MONITOR_DEVICES=all` and host PID sharing for full visibility. Without privileged mode, per-MIG inventory, memory and activity still work, while GPU-level memory fields and per-process lists read `[Insufficient Permissions]`. See the [chart README](../charts/nvidia-gpu-exporter/README.md#per-process-gpu-metrics) for the Kubernetes `securityContext` block.
- **Series cardinality**: Because the `pid` label changes as processes start and stop, short-lived processes create short-lived time series. This is why per-process collection is opt-in.
- **Subprocess cost in `exec` mode**: Enabling per-process collection on the `exec` backend adds one `nvidia-smi -q -d PIDS` run per collection plus one `nvidia-smi pmon -c 1` run per 4 active non-MIG GPUs (~85ms total on a single local GPU). Pair it with `--collect.interval` on large multi-GPU nodes or when scraping remotely over `ssh`.

### Workload attribution

On Linux, `--collect.compute-apps-identity` reads `/proc/<pid>/cgroup` and adds `container_id` (Docker, containerd, CRI-O, Podman) and `systemd_unit` (such as `ollama.service`) labels to the per-process series from `--collect.compute-apps` and `--collect.graphics-apps` (synthesized on any platform in `demo` mode):

```bash
# Host binary or systemd service on Linux
nvidia_gpu_exporter --collect.compute-apps --collect.compute-apps-identity

# Docker container (--pid=host is required to see host and sibling-container PIDs)
docker run -d --name nvidia_gpu_exporter --restart unless-stopped \
  --gpus all -e NVIDIA_DRIVER_CAPABILITIES=utility --pid=host -p 9835:9835 \
  utkuozdemir/nvidia_gpu_exporter:latest \
  --collect.compute-apps --collect.compute-apps-identity
```

It cannot be combined with a non-default `--nvidia-smi-command`. For Kubernetes (`hostPID: true`), see the [Helm chart README](../charts/nvidia-gpu-exporter/README.md#workload-attribution). For label details and Kubernetes PromQL joins, see [METRICS.md](METRICS.md#workload-attribution-and-kubernetes-joins).

On MIG-enabled GPUs, processes are attributed to the parent GPU's UUID by default. Add `--collect.compute-apps-mig` to attach `gpu_instance_id` and `compute_instance_id` labels (`nvml`, `exec` and `demo`). Per-process utilization (`*_app_*_utilization_ratio`) is omitted on MIG-enabled GPUs (synthesized in `demo` mode).

## Slurm job attribution

On Linux HPC nodes running Slurm, `--collect.slurm-jobs-dir` reads per-job GPU allocation files written by Slurm Prolog and Epilog hooks and exports `nvidia_smi_slurm_job_info`.

It requires Linux (or `--collect.backend=demo` on any OS) and cannot be combined with a custom `--nvidia-smi-command`. See [SLURM.md](SLURM.md) for the hook scripts, `slurm.conf` setup, Docker SELinux mount options, and PromQL join queries.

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

`--collect.backend=demo` serves synthetic data matching the `nvml` backend's metric surface, with no GPU, driver or Linux required:

```bash
nvidia_gpu_exporter --collect.backend demo
```

The built-in setup simulates two H200 GPUs, a MIG topology on the first GPU, the second GPU sliced into two vGPUs as on a hypervisor host, and a pre-seeded XID history. Pass `--demo-config` to customize the scenario:

```yaml
# Embedded captures:
# linux-x86_64__nvidia-h200__590.48.01.txt
# linux-x86_64__nvidia-geforce-rtx-4080-super__595.71.05.txt
capture: linux-x86_64__nvidia-h200__590.48.01.txt
state: load      # idle or load
gpus: 4          # replicate the captured GPU into this many
fluctuate: true  # jitter moving values between scrapes
extras:
  seed: 42
  energy-fallback-power-watts: 120
  pcie:
    tx-bytes-per-second: {min: 0.2e9, max: 3e9}
    rx-bytes-per-second: {min: 0.5e9, max: 8e9}
  mig:
    - gpu: 0         # index into the simulated GPU list
      instances:
        - {gi: 2, profile: 3g.71gb, cis: 2, busy: true}
        - {gi: 7, profile: 1g.18gb}
  vgpu:
    - gpu: 1         # simulated as a hypervisor host GPU in vGPU mode
      type: NVIDIA H200-70C  # size is read from the name, or set memory-total-bytes
      instances:
        - {busy: true}
        - {}
  xids:
    initial: [{gpu: 1, xid: 79, count: 2}]
    interval: 10m    # omit to disable periodic XID injection
    codes: [13, 31, 79]
```

The top-level keys (`capture`, `state`, `gpus`, `fluctuate`) configure the embedded fake `nvidia-smi` (see `cmd/fake-nvidia-smi` for the full key reference), and `extras` configures the synthesized NVML-only families. The config file is re-read on every collection cycle so edits apply without a restart (including refreshing `cuda_version` if switching captures changes `driver_version`).

Differences from the real `nvml` backend worth knowing when developing dashboards:

- PCIe throughput is always on for every GPU in `demo` mode, whereas on `nvml` it is exported by default only on non-MIG GPUs with GPM and requires `--collect.pcie-throughput` elsewhere.
- Per-process utilization is synthesized on every GPU in `demo` mode so a single card can exercise both MIG and process panels at once, whereas `nvml` omits `*_app_*_utilization_ratio` on MIG-enabled GPUs.
- C2C families (`nvidia_smi_c2c_links`, `nvidia_smi_c2c_active_links`, `nvidia_smi_c2c_throughput_*`) and signed T.Limit thresholds (`nvidia_smi_temperature_tlimit_threshold_*`) are not synthesized in `demo` mode because the default demo topology simulates PCIe GPUs with absolute thermal thresholds.
- A simulated vGPU host GPU uses one configured vGPU type, whereas a real GPU can host any supported type. Every simulated vGPU reports utilization on every cycle, whereas `nvml` omits utilization series when the driver returns no reading. A GPU cannot have both a `mig` and a `vgpu` entry.
- For deterministic values across runs, set `extras.seed` and `fluctuate: false`.
