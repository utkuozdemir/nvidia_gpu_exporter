#!/bin/sh
# Slurm Epilog for nvidia_gpu_exporter.
# Removes the job allocation file written by prolog.sh.
# Always exits 0 because a non-zero Epilog exit puts the Slurm node into DRAIN.

trap 'exit 0' EXIT HUP INT TERM

# Slurm runs Epilog hooks with no default PATH.
PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin${PATH:+:$PATH}"
export PATH

DIR="${NVIDIA_GPU_EXPORTER_SLURM_DIR:-/run/nvidia_gpu_exporter/slurm}"
JOB_ID="${SLURM_JOB_ID:-}"

case "$JOB_ID" in
  '' | *[!0-9]*) exit 0 ;;
esac

rm -f -- "$DIR/$JOB_ID.job" 2> /dev/null || true
exit 0
