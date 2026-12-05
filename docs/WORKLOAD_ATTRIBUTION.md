# Workload attribution

`nvidia_gpu_exporter` can report GPU memory and engine utilization per process, and map each process to its container, systemd service, or MIG instance.

For Slurm HPC job attribution (linking active Slurm jobs to GPUs and MIG devices without per-process PID scraping), see [SLURM.md](SLURM.md).

- [Enabling per-process metrics](#enabling-per-process-metrics)
- [Operational details](#operational-details)
- [Exported metrics](#exported-metrics)
- [Container and systemd identity](#container-and-systemd-identity)
- [MIG attribution](#mig-attribution)
- [Kubernetes joins](#kubernetes-joins)
- [Correlating with vLLM](#correlating-with-vllm)

## Enabling per-process metrics

Per-process collection is opt-in because short-lived processes create short-lived Prometheus series:

- `--collect.compute-apps`: export metrics for processes holding a compute or CUDA MPS context on a GPU (`nvml` reads `GetComputeRunningProcesses` and `GetMPSComputeRunningProcesses`, while `exec` reads `nvidia-smi -q -d PIDS` and `nvidia-smi pmon -c 1`).
- `--collect.graphics-apps`: export matching metrics for processes holding a graphics context (Xorg, Wayland compositors, games, 3D rendering) across `nvml`, `exec` and `demo`.
- `--collect.compute-apps-identity`: add `container_id` and `systemd_unit` labels read from `/proc/<pid>/cgroup` (requires Linux or `--collect.backend=demo`, and `--collect.compute-apps` or `--collect.graphics-apps`).
- `--collect.compute-apps-mig`: add `gpu_instance_id` and `compute_instance_id` labels on MIG-enabled GPUs (requires `--collect.compute-apps` or `--collect.graphics-apps`).

```bash
# Host binary or systemd service on Linux
nvidia_gpu_exporter --collect.compute-apps --collect.compute-apps-identity

# Docker container (--pid=host is required to see host and sibling-container PIDs)
docker run -d --name nvidia_gpu_exporter --restart unless-stopped \
  --gpus all -e NVIDIA_DRIVER_CAPABILITIES=utility --pid=host -p 9835:9835 \
  utkuozdemir/nvidia_gpu_exporter:latest \
  --collect.compute-apps --collect.compute-apps-identity
```

`--collect.compute-apps-identity` cannot be combined with a custom `--nvidia-smi-command`. For Kubernetes (`hostPID: true`), see the [Helm chart README](../charts/nvidia-gpu-exporter/README.md#workload-attribution).

## Operational details

- **Container PID visibility**: Process visibility follows the PID namespace. Run the container with `--pid=host` (Docker) or `hostPID: true` (Kubernetes) to see processes from other containers and pods. A host that mounts `/proc` with `hidepid` hides other users' process names from the exporter's non-root uid.
- **Windows WDDM**: The driver does not report per-process memory in WDDM mode, so `used_memory_bytes` is omitted while `compute_app_info` and `compute_apps` still work.
- **MIG container permissions**: A containerized exporter on a MIG-enabled GPU needs privileged mode, `NVIDIA_MIG_MONITOR_DEVICES=all` and host PID sharing for full visibility. Without privileged mode, per-MIG inventory, memory and activity still work, while GPU-level memory fields and per-process lists read `[Insufficient Permissions]`. See the [Helm chart README](../charts/nvidia-gpu-exporter/README.md#per-process-gpu-metrics) for the Kubernetes `securityContext` block.
- **Subprocess cost in `exec` mode**: Enabling per-process collection on the `exec` backend adds one `nvidia-smi -q -d PIDS` run per collection plus one `nvidia-smi pmon -c 1` run per 4 active non-MIG GPUs (about 85ms total on a single local GPU). Pair it with `--collect.interval` on large multi-GPU nodes or when scraping remotely over `ssh`.

## Exported metrics

With `--collect.compute-apps`, the exporter emits one set of series per process holding a compute or CUDA MPS context on a GPU:

```text
# HELP nvidia_smi_compute_app_info A metric with a constant '1' value labeled by the identity of a process with a compute context on a GPU.
# TYPE nvidia_smi_compute_app_info gauge
nvidia_smi_compute_app_info{pid="10291",process_name="/root/tools/memhog",uuid="00000000-0000-0000-0000-000000000000"} 1
nvidia_smi_compute_app_info{pid="10309",process_name="./gpu_burn",uuid="00000000-0000-0000-0000-000000000000"} 1
# HELP nvidia_smi_compute_app_used_memory_bytes GPU memory used by the process. Absent when the driver cannot report it (e.g. Windows WDDM).
# TYPE nvidia_smi_compute_app_used_memory_bytes gauge
nvidia_smi_compute_app_used_memory_bytes{pid="10291",process_name="/root/tools/memhog",uuid="00000000-0000-0000-0000-000000000000"} 2.690646016e+09
nvidia_smi_compute_app_used_memory_bytes{pid="10309",process_name="./gpu_burn",uuid="00000000-0000-0000-0000-000000000000"} 2.9605494784e+10
# HELP nvidia_smi_compute_apps Number of processes with a compute context on the GPU.
# TYPE nvidia_smi_compute_apps gauge
nvidia_smi_compute_apps{uuid="00000000-0000-0000-0000-000000000000"} 2
# HELP nvidia_smi_compute_apps_last_collect_success Whether the most recent per-process collection succeeded (1) or not (0)
# TYPE nvidia_smi_compute_apps_last_collect_success gauge
nvidia_smi_compute_apps_last_collect_success 1
```

`nvidia_smi_compute_apps` reports `0` for an idle GPU. When the per-process query fails, all per-process series are omitted and `nvidia_smi_compute_apps_last_collect_success` reads `0`, so a failed query never looks like an idle GPU.

With `--collect.compute-apps`, the exporter also emits up to six per-process engine utilization gauges (`0.0` to `1.0`) on the same label set:

- `nvidia_smi_compute_app_sm_utilization_ratio`: SM (3D/compute) utilization ratio of the process over the driver's recent sampling window.
- `nvidia_smi_compute_app_memory_utilization_ratio`: memory bandwidth utilization ratio of the process over the driver's recent sampling window.
- `nvidia_smi_compute_app_encoder_utilization_ratio`: video encoder (NVENC) utilization ratio of the process over the driver's recent sampling window.
- `nvidia_smi_compute_app_decoder_utilization_ratio`: video decoder (NVDEC) utilization ratio of the process over the driver's recent sampling window.
- `nvidia_smi_compute_app_jpeg_utilization_ratio`: JPEG engine (NVJPG) utilization ratio of the process over the driver's recent sampling window.
- `nvidia_smi_compute_app_ofa_utilization_ratio`: Optical Flow Accelerator (OFA) utilization ratio of the process over the driver's recent sampling window.

Active processes that were idle during the sampling window report `0`. On `nvml`, R550 and newer drivers read all six engines via `nvmlDeviceGetProcessesUtilizationInfo`, while older drivers fall back to `nvmlDeviceGetProcessUtilization` and omit `jpeg` and `ofa`. On `exec`, `nvidia-smi pmon -c 1` supplies the utilization percentages. On non-MIG GPUs, `-` cells in columns present in the `pmon` header report `0`, while columns absent from older `pmon` headers (such as pre-R550 `jpg` and `ofa`) are omitted. When per-process utilization is unavailable (such as on MIG-enabled GPUs, or inside a container without host PID visibility where `pmon` cannot observe host PIDs), the utilization series are omitted while `*_app_info` and `*_app_used_memory_bytes` are still served.

`--collect.graphics-apps` emits the matching series for processes holding a graphics context on a GPU (`nvidia_smi_graphics_app_info`, `nvidia_smi_graphics_app_used_memory_bytes`, `nvidia_smi_graphics_app_sm_utilization_ratio`, `nvidia_smi_graphics_app_memory_utilization_ratio`, `nvidia_smi_graphics_app_encoder_utilization_ratio`, `nvidia_smi_graphics_app_decoder_utilization_ratio`, `nvidia_smi_graphics_app_jpeg_utilization_ratio`, `nvidia_smi_graphics_app_ofa_utilization_ratio`, `nvidia_smi_graphics_apps`, and `nvidia_smi_graphics_apps_last_collect_success`). A process that holds both a compute and a graphics context appears in both families and shares the same PID-level utilization reading.

## Container and systemd identity

With `--collect.compute-apps-identity`, the per-process `*_app_info`, `*_app_used_memory_bytes`, and `*_app_*_utilization_ratio` series carry two best-effort workload identity labels read from `/proc/<pid>/cgroup` on Linux (synthesized in `demo` mode, and requiring host PID visibility when the exporter runs in a container):

- `container_id`: the lowercase 64-character hexadecimal container ID for processes running inside a Docker, containerd, CRI-O or Podman container, or empty when no recognized container cgroup could be read.
- `systemd_unit`: the innermost systemd unit in the process's cgroup path when that unit is a `.service` (for example `ollama.service`), or empty when `container_id` is set, when the innermost unit is a `.scope` (such as a login session or `init.scope`), or when it is the user manager (`user@<uid>.service`).

The two labels are mutually exclusive: a container running under a runtime service (such as `docker.service` or a Podman Quadlet unit) reports `container_id` and leaves `systemd_unit` empty. An empty label means no recognized container or service cgroup was readable (for example, a process in a login session, a process that exited before `/proc/<pid>/cgroup` was read, or an inaccessible `/proc`). It is opt-in because it changes the label set of the per-process series.

## MIG attribution

On MIG-enabled GPUs, processes are attributed to the parent GPU's UUID by default. Add `--collect.compute-apps-mig` to attach `gpu_instance_id` and `compute_instance_id` labels to the per-process series (`nvml`, `exec` and `demo`), empty for processes on non-MIG GPUs. It is opt-in because it changes the label set of the per-process series.

## Kubernetes joins

On Kubernetes, join `container_id` against `kube_pod_container_info` from `kube-state-metrics` in the same cluster (after stripping its runtime scheme prefix such as `containerd://`) to attribute per-process GPU memory (or engine utilization via `nvidia_smi_compute_app_*_utilization_ratio`) to a pod and container:

```promql
nvidia_smi_compute_app_used_memory_bytes{container_id!=""}
  * on (container_id) group_left (namespace, pod, container)
    max by (container_id, namespace, pod, container) (
      label_replace(
        kube_pod_container_info{container_id!=""},
        "container_id", "$1", "container_id", "^[a-z0-9-]+://([0-9a-f]{64})$"
      )
    )
```

## Correlating with vLLM

When running `vLLM` (or another inference server that exports Prometheus metrics) alongside `nvidia_gpu_exporter`, the same `container_id` join bridges the GPU's `uuid` to the `vLLM` pod (`namespace`, `pod`). Once `uuid` is mapped to `(namespace, pod)`, any per-GPU series (`nvidia_smi_power_draw_watts`, `nvidia_smi_energy_joules_total`, `nvidia_smi_temperature_gpu`, `nvidia_smi_dram_bandwidth_utilization_ratio`) can be grouped by pod or joined with `vLLM` series:

```promql
max by (uuid, namespace, pod) (
  nvidia_smi_compute_app_info{container_id!=""}
    * on (container_id) group_left (namespace, pod)
      max by (container_id, namespace, pod) (
        label_replace(
          kube_pod_container_info{container_id!=""},
          "container_id", "$1", "container_id", "^[a-z0-9-]+://([0-9a-f]{64})$"
        )
      )
)
```

To compute GPU energy in joules per generated token over a 1-hour window on a dedicated single-workload node, use the hardware energy counter in `nvml` mode:

```promql
sum(increase(nvidia_smi_energy_joules_total[1h]))
  / (sum(increase(vllm:generation_tokens_total[1h])) > 0)
```

In `exec` mode, where `nvidia_smi_energy_joules_total` is not available, integrate sampled power draw over the same window (`1 W * 3600 s = 3600 J`):

```promql
sum(avg_over_time(nvidia_smi_power_draw_watts[1h]) * 3600)
  / (sum(increase(vllm:generation_tokens_total[1h])) > 0)
```

On nodes running multiple `vLLM` pods on dedicated GPUs, join the numerator with the `(uuid, namespace, pod)` mapping above and aggregate both sides `by (namespace, pod)`.

Keep three constraints in mind for clean attribution:

- Use the same lookback window (`[1h]` above) in both the numerator and the denominator.
- Filter zero-token windows (`> 0` on the denominator) so idle periods do not divide idle GPU baseload power by zero or near-zero token counts.
- `nvidia_smi_energy_joules_total` and `nvidia_smi_power_draw_watts` are per-GPU, and `nvidia_smi_compute_app_info` reflects whichever pod holds a CUDA context at query time. Per-pod energy attribution over a window like `[1h]` requires dedicated GPU assignment where that single pod held the GPU across the window (no time-slicing, pod replacement or other GPU process on the same physical GPU).
