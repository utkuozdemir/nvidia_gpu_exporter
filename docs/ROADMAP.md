# Roadmap

Direction and boundaries for `nvidia_gpu_exporter` for the next year and beyond. This is a side project, so there are no fixed dates.

## Direction

- Track new GPU generations and driver features. As newer GPUs, drivers, and `go-nvml` bindings expose new telemetry, add it as Prometheus metrics and update the official Grafana dashboards.
- Support real-world GPU environments as users bring them up, including Kubernetes, Slurm/HPC clusters, MIG, vGPU, mixed fleets, virtualized hosts, and Windows.
- Keep growing the capture corpus. Every recorded `nvidia-smi` output from a GPU, driver, or OS the tests have not seen extends the test matrix. This is the easiest way to contribute.
- Keep the single-binary footprint small, keep older and newer drivers working, and keep existing metric names stable.

## Not doing

- Other GPU vendors. AMD or Apple GPUs belong in a separate project, not as a backend here.
- Renaming or relabeling established metrics. Metric names are a public contract with dashboards and alerts built on them. New telemetry gets new names.
- A web UI. Grafana is the UI, and the two official dashboards are maintained here.
