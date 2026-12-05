# nvidia_gpu_exporter

[![build](https://img.shields.io/github/actions/workflow/status/utkuozdemir/nvidia_gpu_exporter/build.yml?branch=main&label=build&style=flat-square)](https://github.com/utkuozdemir/nvidia_gpu_exporter/actions/workflows/build.yml)
[![coverage](https://img.shields.io/codecov/c/github/utkuozdemir/nvidia_gpu_exporter/main?style=flat-square)](https://codecov.io/gh/utkuozdemir/nvidia_gpu_exporter)
[![OpenSSF scorecard](https://img.shields.io/ossf-scorecard/github.com/utkuozdemir/nvidia_gpu_exporter?label=openssf%20scorecard&style=flat-square)](https://scorecard.dev/viewer/?uri=github.com/utkuozdemir/nvidia_gpu_exporter)
[![latest release](https://img.shields.io/github/v/release/utkuozdemir/nvidia_gpu_exporter?style=flat-square)](https://github.com/utkuozdemir/nvidia_gpu_exporter/releases)
[![license](https://img.shields.io/github/license/utkuozdemir/nvidia_gpu_exporter?style=flat-square)](https://github.com/utkuozdemir/nvidia_gpu_exporter/blob/main/LICENSE)
[![OpenSSF best practices](https://img.shields.io/cii/level/14375?label=openssf%20best%20practices&style=flat-square)](https://www.bestpractices.dev/projects/14375)

[![release downloads](https://img.shields.io/github/downloads/utkuozdemir/nvidia_gpu_exporter/total?style=flat-square)](https://github.com/utkuozdemir/nvidia_gpu_exporter/releases)
[![Docker pulls](https://img.shields.io/docker/pulls/utkuozdemir/nvidia_gpu_exporter?style=flat-square)](https://hub.docker.com/r/utkuozdemir/nvidia_gpu_exporter)
[![Nvidia GPU Metrics dashboard imports](https://img.shields.io/badge/dynamic/json?url=https%3A%2F%2Fgrafana.com%2Fapi%2Fdashboards%2F14574&query=%24.downloads&label=gpu%20metrics%20dashboard&suffix=%20imports&color=F46800&logo=grafana&logoColor=white&style=flat-square)](https://grafana.com/grafana/dashboards/14574)
[![Nvidia GPU Overview dashboard imports](https://img.shields.io/badge/dynamic/json?url=https%3A%2F%2Fgrafana.com%2Fapi%2Fdashboards%2F25547&query=%24.downloads&label=gpu%20overview%20dashboard&suffix=%20imports&color=F46800&logo=grafana&logoColor=white&style=flat-square)](https://grafana.com/grafana/dashboards/25547)
[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/nvidia-gpu-exporter&style=flat-square)](https://artifacthub.io/packages/helm/nvidia-gpu-exporter/nvidia-gpu-exporter)
[![winget](https://img.shields.io/winget/v/utkuozdemir.nvidia_gpu_exporter?style=flat-square)](docs/INSTALL.md#winget)

Prometheus exporter for NVIDIA GPUs, reading metrics directly from the NVIDIA driver library (NVML) or through `nvidia-smi`.
Can also attribute per-process GPU usage to containers, systemd services and MIG instances.
Runs on Linux, Windows and macOS, on bare metal, in Docker or on Kubernetes.

---

> [!WARNING]
> Heads up: this is a side project I maintain in my spare time. I might take a long time to look at issues or PRs, or not get to them at all. Sorry in advance, and thanks for understanding.

---

## Overview

The exporter collects utilization, memory, power, thermals, clocks, throttling reasons, ECC errors, encoder/decoder stats and per-process GPU usage, and exposes them as `nvidia_smi_*` Prometheus metrics.

It supports two hardware collection backends and a synthetic `demo` backend that share the same metric schema (metric names, base units, label sets and enum mappings) whenever they expose the same data (see [CONFIGURE.md](docs/CONFIGURE.md#native-nvml-backend)):

- **Native NVML (`nvml`, default on Linux and Windows)**: reads `libnvidia-ml.so.1` on Linux and `nvml.dll` on Windows in-process without spawning `nvidia-smi`. In addition to the shared metrics, it exports families only the driver library provides: XID and MIG XID error counters, total energy consumed, per-MIG-instance metrics, per-vGPU metrics on hypervisor hosts, whole-GPU GPM activity ratios, PCIe throughput, replay and AER error counters, NVLink and C2C link metrics, per-fan speeds and RPM, BAR1 memory usage, thermal thresholds, and power source state.
- **`nvidia-smi` subprocess (`exec`, default on macOS and Linux `-static`)**: runs `nvidia-smi` and parses its output (GPU CSV plus `-q -d PIDS` and `pmon -c 1` when per-process collection is enabled). Works as a static binary with zero C bindings on any platform where `nvidia-smi` exists, isolates the exporter from stuck driver calls, auto-discovers brand-new driver fields, and supports custom wrapper commands (`ssh`, `sudo`). Pass `--collect.backend=exec` on Linux or Windows to use it.
- **Synthetic demo (`demo`)**: serves realistic synthetic metrics covering the NVML surface on any platform without a GPU or driver, enabled with `--collect.backend=demo` (see [Demo mode](#demo-mode)).

## Quick start

On a Linux machine with the NVIDIA driver and the NVIDIA Container Toolkit:

```bash
docker run -d --name nvidia_gpu_exporter --restart unless-stopped \
  --gpus all -e NVIDIA_DRIVER_CAPABILITIES=utility -p 9835:9835 \
  utkuozdemir/nvidia_gpu_exporter:latest
curl http://localhost:9835/metrics
```

Pass `--collect.backend=exec` after the image name if you prefer the `nvidia-smi` subprocess backend.

No GPU at hand? `nvidia_gpu_exporter --collect.backend demo` serves realistic synthetic metrics on any machine. For Windows, macOS, packages, Kubernetes and running without Docker, see [INSTALL.md](docs/INSTALL.md).

## Workload attribution

The exporter can report GPU memory and (on non-MIG GPUs) engine utilization per process. It can also tie each process to its container (Docker, containerd, CRI-O, Podman) or systemd service (such as `ollama.service`) on Linux, and to its MIG instance on MIG GPUs.

On Kubernetes, those container IDs join with `kube-state-metrics` in PromQL to group per-process memory and utilization by namespace, pod and container, including when multiple pods time-slice a GPU.

In containers this uses host PID visibility (`--pid=host` / `hostPID: true`), and needs no container runtime socket or Kubernetes API permissions. It is opt-in: see [WORKLOAD_ATTRIBUTION.md](docs/WORKLOAD_ATTRIBUTION.md) for the flags, metrics, Kubernetes joins, and `vLLM` queries.

On Slurm HPC nodes, `--collect.slurm-jobs-dir` reads per-job allocation files written by Slurm Prolog and Epilog hooks and exports `nvidia_smi_slurm_job_info` (`job_id`, `job_user`, `job_partition`) for PromQL joins against per-GPU and MIG metrics. See [SLURM.md](docs/SLURM.md).

## Use cases

- Datacenter, prosumer and consumer GPUs (from H200/B200 and L40S to GeForce/RTX) monitored with one uniform metric schema and official Grafana dashboards
- Kubernetes clusters, Slurm/HPC nodes, edge boxes and single hosts that want GPU metrics and alerts as a single binary or lightweight DaemonSet without requiring the NVIDIA GPU Operator
- Virtualized or restricted setups (vGPU guests and hypervisor hosts, MIG slices, locked-down containers, WSL2)
- Mixed fleets of old and new cards across Linux and Windows
- Remote monitoring of another host over an `ssh` wrapper command (`exec` backend)

It serves as a standalone alternative to [DCGM-exporter](https://github.com/NVIDIA/dcgm-exporter), reading NVML and `nvidia-smi` directly.

## Demo mode

Demo mode serves realistic synthetic metrics covering the full NVML surface, with no GPU, driver or Linux required:

```bash
nvidia_gpu_exporter --collect.backend demo
```

By default it simulates two H200 GPUs with fluctuating values, a MIG topology, a hypervisor-host vGPU topology and an XID error history. The simulated setup is configurable, see [DEMO.md](docs/DEMO.md).

## Visualization

There are two official Grafana dashboards, and they link to each other in Grafana:

- [Nvidia GPU Metrics](https://grafana.com/grafana/dashboards/14574) (ID `14574`), the per-GPU detail view.
- [Nvidia GPU Overview](https://grafana.com/grafana/dashboards/25547) (ID `25547`), which compares all GPUs of a node side by side and drills down into the detail dashboard.

Import either by ID in Grafana (*Dashboards* - *New* - *Import*), or enable `grafanaDashboard` in the Helm chart to get both provisioned automatically. The JSON files also live under [docs/grafana](docs/grafana).

![Nvidia GPU Metrics](https://raw.githubusercontent.com/utkuozdemir/nvidia_gpu_exporter/main/docs/grafana/dashboard.png)

![Nvidia GPU Overview](https://raw.githubusercontent.com/utkuozdemir/nvidia_gpu_exporter/main/docs/grafana/dashboard-overview.png)

## Installation

[INSTALL.md](docs/INSTALL.md) covers every platform:

- **Linux**: `deb`/`rpm` packages (glibc 2.34+), binary archives (default NVML and `-static`), and a systemd unit
- **Docker**: container images on [Docker Hub](https://hub.docker.com/r/utkuozdemir/nvidia_gpu_exporter) and [GHCR](https://github.com/utkuozdemir/nvidia_gpu_exporter/pkgs/container/nvidia_gpu_exporter)
- **Kubernetes**: the [Helm chart](charts/nvidia-gpu-exporter) on [Artifact Hub](https://artifacthub.io/packages/helm/nvidia-gpu-exporter/nvidia-gpu-exporter) (including Prometheus alert rules and Grafana dashboards) or a plain DaemonSet
- **Windows**: `winget`, Scoop, a native Windows service, or an all-in-one PowerShell script that also sets up Prometheus and Grafana
- **macOS**: binary archive for remote scraping over SSH

Release artifacts, container images, and Helm charts are signed and carry GitHub build provenance attestations. See [INSTALL.md](docs/INSTALL.md#verifying-what-you-downloaded) for verification commands and [SECURITY_MODEL.md](docs/SECURITY_MODEL.md) for the security model.

## Documentation

- [CONFIGURE.md](docs/CONFIGURE.md): flags, collection backends, background collection, timeouts and `/-/gpu-healthy`.
- [METRICS.md](docs/METRICS.md): metric families, labels, enum mappings, and MIG, vGPU, and XID semantics.
- [WORKLOAD_ATTRIBUTION.md](docs/WORKLOAD_ATTRIBUTION.md): per-process metrics, container and systemd identity, MIG attribution, and Kubernetes / `vLLM` PromQL joins.
- [SLURM.md](docs/SLURM.md): Slurm job attribution hooks, setup, `nvidia_smi_slurm_job_info`, and PromQL joins.
- [DEMO.md](docs/DEMO.md): synthetic demo mode configuration and differences from the real `nvml` backend.

## Contributing

See [CONTRIBUTING.md](.github/CONTRIBUTING.md) for the development setup, [ROADMAP.md](docs/ROADMAP.md) for what is planned, and [GOVERNANCE.md](.github/GOVERNANCE.md) for how decisions are made.

### Contribute a GPU capture

The test suite replays recorded `nvidia-smi` output and NVML symbol lists from real hardware across GPU models, driver versions and operating systems. Recording a capture from a GPU or driver version not yet in the corpus takes one command:

```bash
./internal/captures/collect.sh          # add --load for an under-load sample too
```

It runs read-only, masks identifiers (GPU UUID, serial, hostname) by default, and writes one `.txt` file. Commit it and open a PR, or attach it to an issue. See [internal/captures/README.md](internal/captures/README.md).

## Star History

<!-- markdownlint-disable no-inline-html -->
<a href="https://github.com/utkuozdemir/nvidia_gpu_exporter/stargazers">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/utkuozdemir/star-charts/main/charts/utkuozdemir/nvidia_gpu_exporter/dark.svg" />
    <img alt="Star history of utkuozdemir/nvidia_gpu_exporter" src="https://raw.githubusercontent.com/utkuozdemir/star-charts/main/charts/utkuozdemir/nvidia_gpu_exporter/light.svg" />
  </picture>
</a>
<!-- markdownlint-enable no-inline-html -->
