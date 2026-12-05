# Demo mode

`--collect.backend=demo` serves synthetic data matching the `nvml` backend's metric surface, with no GPU, driver or Linux required:

```bash
nvidia_gpu_exporter --collect.backend demo
```

The built-in setup simulates two H200 GPUs, a MIG topology on the first GPU, the second GPU sliced into two vGPUs as on a hypervisor host, and a pre-seeded XID history.

## Customizing the scenario

Pass `--demo-config` to load a custom YAML configuration:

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

The top-level keys (`capture`, `state`, `gpus`, `fluctuate`) configure the embedded fake `nvidia-smi` (see [cmd/fake-nvidia-smi](../cmd/fake-nvidia-smi) for the full key reference), and `extras` configures the synthesized NVML-only families. The config file is re-read on every collection cycle so edits apply without a restart (including refreshing `cuda_version` if switching captures changes `driver_version`).

For a full local Prometheus, Grafana and Alertmanager stack running several simulated machines, see [hack/compose/README.md](../hack/compose/README.md).

## Differences from the real nvml backend

Keep these differences in mind when developing dashboards or alert rules against `demo`:

- PCIe throughput is always on for every GPU in `demo` mode, whereas on `nvml` it is exported by default only on non-MIG GPUs with GPM and requires `--collect.pcie-throughput` elsewhere.
- Per-process utilization is synthesized on every GPU in `demo` mode so a single card can exercise both MIG and process panels at once, whereas `nvml` omits `*_app_*_utilization_ratio` on MIG-enabled GPUs.
- C2C families (`nvidia_smi_c2c_links`, `nvidia_smi_c2c_active_links`, `nvidia_smi_c2c_throughput_*`) and signed T.Limit thresholds (`nvidia_smi_temperature_tlimit_threshold_*`) are not synthesized in `demo` mode because the default demo topology simulates PCIe GPUs with absolute thermal thresholds.
- A simulated vGPU host GPU uses one configured vGPU type, whereas a real GPU can host any supported type. Every simulated vGPU reports utilization on every cycle, whereas `nvml` omits utilization series when the driver returns no reading. A GPU cannot have both a `mig` and a `vgpu` entry.
- For deterministic values across runs, set `extras.seed` and `fluctuate: false`.
