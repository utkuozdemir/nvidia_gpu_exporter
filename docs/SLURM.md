# Slurm job attribution

`nvidia_gpu_exporter` can link active Slurm jobs to the GPUs and MIG devices allocated to them on Linux compute nodes.

Instead of adding job labels to every per-GPU metric, the exporter exposes one joinable info metric (`nvidia_smi_slurm_job_info`). This keeps hardware counters (`nvidia_smi_energy_joules_total`, PCIe, NVLink, XID) continuous across job boundaries and keeps Prometheus series counts low.

## Requirements

- Linux host with Slurm (or `--collect.backend=demo` on any OS for local testing by writing `.job` files with UUIDs from the demo scrape).
- Local GPU collection (`nvml` or default `exec`). `--collect.slurm-jobs-dir` cannot be combined with a custom `--nvidia-smi-command`.
- MIG attribution requires `nvml` or `demo`, because `exec` does not collect MIG device metadata.

## Setup

Reference POSIX shell hooks live in [install/slurm/prolog.sh](../install/slurm/prolog.sh) and [install/slurm/epilog.sh](../install/slurm/epilog.sh). The `.deb` and `.rpm` packages install them under `/usr/share/nvidia-gpu-exporter/slurm/`. The release archives include them under `slurm/`.

1. On a compute node, check your existing Slurm hook configuration before editing `slurm.conf`:

   ```bash
   scontrol show config | grep -E '^(Prolog|Epilog)'
   ```

2. Copy both hook scripts to each compute node, owned by `root` with mode `0755`. The commands below use the `.deb` and `.rpm` path (`/usr/share/nvidia-gpu-exporter/slurm/`). If you installed from a release archive or run the exporter in Docker (the container image does not bundle the hooks), substitute the `slurm/` directory from the release archive. If your cluster already has a single `Prolog` or `Epilog` script and you switch to a directory glob, move the existing script into that directory first so it keeps running:

   ```bash
   sudo install -d -m 0755 /etc/slurm/prolog.d /etc/slurm/epilog.d
   sudo install -m 0755 /usr/share/nvidia-gpu-exporter/slurm/prolog.sh /etc/slurm/prolog.d/nvidia-gpu-exporter.sh
   sudo install -m 0755 /usr/share/nvidia-gpu-exporter/slurm/epilog.sh /etc/slurm/epilog.d/nvidia-gpu-exporter.sh
   ```

3. Update `/etc/slurm/slurm.conf` to run the hook directories, keeping any existing `PrologFlags` values, then reload `slurmctld` and `slurmd`:

   ```text
   PrologFlags=Alloc
   Prolog=/etc/slurm/prolog.d/*
   Epilog=/etc/slurm/epilog.d/*
   ```

   Adding `Alloc` to `PrologFlags` runs the Prolog when Slurm allocates the GPU, so idle allocations (such as `salloc` with no active step) appear in metrics too. Both hooks never call `nvidia-smi` or `scontrol`, set their own `PATH`, and always exit `0` so a filesystem error never puts a Slurm node into `DRAIN`.

4. Enable `--collect.slurm-jobs-dir=/run/nvidia_gpu_exporter/slurm` on `nvidia_gpu_exporter`.

   For a `.deb`, `.rpm`, or systemd install, add a drop-in with `sudo systemctl edit nvidia_gpu_exporter` and restart the service:

   ```ini
   [Service]
   ExecStart=
   ExecStart=/usr/bin/nvidia_gpu_exporter --collect.slurm-jobs-dir=/run/nvidia_gpu_exporter/slurm
   ```

   For a standalone binary or Docker container (bind-mount the host directory read-only):

   ```bash
   # Standalone binary on Linux
   nvidia_gpu_exporter --collect.slurm-jobs-dir=/run/nvidia_gpu_exporter/slurm

   # Docker container (install the hooks on the host from a release archive)
   docker run -d --name nvidia_gpu_exporter --restart unless-stopped \
     --gpus all -e NVIDIA_DRIVER_CAPABILITIES=utility \
     -v /run/nvidia_gpu_exporter/slurm:/run/nvidia_gpu_exporter/slurm:ro \
     -p 9835:9835 utkuozdemir/nvidia_gpu_exporter:latest \
     --collect.slurm-jobs-dir=/run/nvidia_gpu_exporter/slurm
   ```

   If the host enforces SELinux (such as Fedora or RHEL), mount the directory with `:ro,z` instead of `:ro` so the unprivileged container (`uid 65534`) can read the files while `slurmd` continues writing new jobs.

   Keep the directory under `/run` (`tmpfs`) so reboots clear old files automatically. Do not add `RuntimeDirectory=` to `nvidia_gpu_exporter.service`. Systemd deletes a service's runtime directory on restart and upgrade, which removes files for running jobs.

## How GPU matching works

When a GPU job starts, `prolog.sh` writes one file `<job_id>.job` atomically (write dotfile, `chmod 0644`, `mv -f`) using plain `key=value` lines:

```ini
job_id=12345
job_user=alice
job_partition=gpu
gpus=GPU-1937b558-347d-0f30-105b-893b98985668
```

When the job ends, `epilog.sh` removes only `<job_id>.job`. Per-job filenames prevent concurrent jobs that share a GPU (via shards or MPS) from overwriting or deleting each other's files.

The exporter matches only GPU UUIDs (`GPU-<uuid>` or bare UUID) and MIG UUIDs (`MIG-<uuid>`, matching `mig_uuid` on `nvidia_smi_mig_info`) against the GPUs and MIG devices detected in the same collection cycle. It never guesses raw numeric indices.

- If `CUDA_VISIBLE_DEVICES` contains `GPU-*` or `MIG-*` tokens, `prolog.sh` writes those UUIDs directly. Slurm 25.11 or newer with `AutoDetect=nvml` (or `AutoDetect=nvidia` on hosts without MIG) passes GPU UUIDs to the Prolog, and `AutoDetect=nvml` passes MIG UUIDs on older releases as well.
- Otherwise, `prolog.sh` reads `SLURM_JOB_GPUS` (so cgroup-remapped indices in `CUDA_VISIBLE_DEVICES` are ignored) and maps each numeric index through `/proc/driver/nvidia/gpus/*/information` only when every GPU has its `Device Minor` equal to its PCI-sorted rank (`0, 1, 2, ...`).
- If minor order and PCI order differ on a host, `prolog.sh` skips numeric indices and logs a syslog warning instead of attributing the job to the wrong GPU. On those hosts (and on hosts whose manual `gres.conf` lists `File=` entries out of minor order), use Slurm 25.11 or newer with `AutoDetect=nvml` (or `AutoDetect=nvidia` without MIG). On older Slurm releases, whole-GPU jobs on hosts with mismatched minor and PCI order produce no job series.

## Exported metric

When `--collect.slurm-jobs-dir` is set, the exporter adds one gauge family:

- `nvidia_smi_slurm_job_info{uuid, gpu_instance_id, compute_instance_id, job_id, job_user, job_partition}` (constant `1`): one series per active `(job, GPU or MIG device)` allocation matching the detected GPUs and MIG devices. `gpu_instance_id` and `compute_instance_id` are empty for whole-GPU allocations and populated for MIG allocations (`nvml` and `demo`).

Cluster identity (`cluster_name`) is omitted from this metric. Set it in Prometheus through `external_labels` or scrape target relabeling.

## PromQL queries

Treat these joins as live dashboard and alert correlation rather than strict job-boundary accounting. The exporter reads the job files right after the GPU query in each cycle, so a scrape during a job handoff can briefly pair the previous job's last GPU reading with the next job's allocation.

### Exclusive whole-GPU jobs

When each physical GPU belongs to at most one job at a time, join instantaneous per-GPU metrics (utilization, memory, power, temperature) onto `nvidia_smi_slurm_job_info`:

```promql
nvidia_smi_utilization_gpu_ratio
  * on (job, instance, uuid) group_left (job_id, job_user, job_partition)
    nvidia_smi_slurm_job_info{gpu_instance_id=""}
```

To find GPUs allocated to a Slurm job that sit idle (for example below 5% GPU utilization):

```promql
(nvidia_smi_utilization_gpu_ratio < 0.05)
  * on (job, instance, uuid) group_left (job_id, job_user, job_partition)
    nvidia_smi_slurm_job_info{gpu_instance_id=""}
```

### Shared-GPU jobs (shards or MPS)

When multiple jobs share one physical GPU, `nvidia_smi_slurm_job_info` is the many-side of the join, so put it on the left (or filter to a single `job_id`):

```promql
nvidia_smi_slurm_job_info{gpu_instance_id=""}
  * on (job, instance, uuid) group_left ()
    nvidia_smi_utilization_gpu_ratio
```

Do not sum whole-GPU power or memory across jobs sharing one GPU. Each job row carries the full board reading.

### MIG jobs

On `nvml` and `demo`, put the aggregated allocation series on the left and the `nvidia_smi_mig_*` memory or activity family (unique per `(uuid, gpu_instance_id)`) on the right. This works when sibling compute instances or shared slices run separate jobs inside the same GPU instance (each row carries the shared GPU-instance reading):

```promql
max by (job, instance, uuid, gpu_instance_id, job_id, job_user, job_partition) (
  nvidia_smi_slurm_job_info{gpu_instance_id!=""}
)
  * on (job, instance, uuid, gpu_instance_id) group_left ()
    nvidia_smi_mig_memory_used_bytes
```

## Operational notes

- If the configured directory does not exist (normal after a reboot before the first GPU job runs), the exporter emits zero job series with no warning.
- Symlinks and non-regular files are ignored. Unreadable directories and malformed `.job` files are logged once per persisting condition. None of these fail GPU collection.
- Reboots clear `/run` automatically. If an Epilog times out or is skipped without a reboot, `<job_id>.job` remains until removed. Any external cleanup script must check that Slurm no longer holds an allocation for that job on the node, including suspended jobs (suspended jobs keep their allocated GPUs and do not re-run the allocation Prolog on resume).
