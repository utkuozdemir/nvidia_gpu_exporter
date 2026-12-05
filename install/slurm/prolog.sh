#!/bin/sh
# Slurm Prolog for nvidia_gpu_exporter.
# Writes one allocation file per GPU job into /run/nvidia_gpu_exporter/slurm
# with GPU or MIG UUIDs only.
# Always exits 0 because a non-zero Prolog exit puts the Slurm node into DRAIN.

trap 'exit 0' EXIT HUP INT TERM

export LC_ALL=C
# Slurm runs Prolog hooks with no default PATH.
PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin${PATH:+:$PATH}"
export PATH

DIR="${NVIDIA_GPU_EXPORTER_SLURM_DIR:-/run/nvidia_gpu_exporter/slurm}"
PROC_GPUS_DIR="${NVIDIA_PROC_GPUS_DIR:-/proc/driver/nvidia/gpus}"
JOB_ID="${SLURM_JOB_ID:-}"

case "$JOB_ID" in
  '' | *[!0-9]*) exit 0 ;;
esac

# Prefer CUDA_VISIBLE_DEVICES when it carries GPU or MIG UUIDs.
# Otherwise use SLURM_JOB_GPUS so cgroup-remapped numeric indices in
# CUDA_VISIBLE_DEVICES do not overwrite global GRES indices.
case "${CUDA_VISIBLE_DEVICES:-}" in
  *GPU-* | *MIG-*) GPUS="$CUDA_VISIBLE_DEVICES" ;;
  *) GPUS="${SLURM_JOB_GPUS:-${CUDA_VISIBLE_DEVICES:-}}" ;;
esac
case "$GPUS" in
  '' | NoDevFiles) exit 0 ;;
esac

sanitize() {
  printf '%s' "$1" | tr -d '\r\n'
}

# Map numeric GPU IDs from /proc/driver/nvidia/gpus/*/information only when
# every GPU has its Device Minor equal to its PCI-sorted rank (0, 1, 2, ...).
# If minor order and PCI order differ, skip numeric IDs instead of picking
# the wrong GPU.
resolve_numeric_map() {
  MAP_OK=1
  MAP_PAIRS=""
  rank=0
  found=0

  for info in "$PROC_GPUS_DIR"/*/information; do
    [ -r "$info" ] || continue
    found=1
    minor=$(awk '/^Device Minor:/ {print $NF; exit}' "$info" 2> /dev/null)
    uuid=$(awk '/^GPU UUID:/ {print $NF; exit}' "$info" 2> /dev/null)
    case "$minor" in
      '' | *[!0-9]*) MAP_OK=0 ;;
      *) [ "$minor" = "$rank" ] || MAP_OK=0 ;;
    esac
    case "$uuid" in
      GPU-*) MAP_PAIRS="$MAP_PAIRS $minor=$uuid" ;;
      *) MAP_OK=0 ;;
    esac
    rank=$((rank + 1))
  done

  [ "$found" -eq 1 ] || MAP_OK=0
}

lookup_minor_uuid() {
  target="$1"
  for pair in $MAP_PAIRS; do
    case "$pair" in
      "$target"=*)
        printf '%s' "${pair#*=}"
        return 0
        ;;
    esac
  done
  return 1
}

MAP_LOADED=0
MAP_OK=0
MAP_PAIRS=""
WARNED_AMBIGUOUS=0
RESOLVED=""

CLEAN_GPUS=$(sanitize "$GPUS")
OLD_IFS="$IFS"
IFS=,
set -f
# shellcheck disable=SC2086 # intentional word-splitting of comma-delimited GPU list
set -- $CLEAN_GPUS
set +f
IFS="$OLD_IFS"

for tok in "$@"; do
  case "$tok" in
    '' | NoDevFiles) continue ;;
    GPU-* | MIG-*)
      RESOLVED="${RESOLVED:+$RESOLVED,}$tok"
      ;;
    *[!0-9]*)
      continue
      ;;
    *)
      if [ "$MAP_LOADED" -eq 0 ]; then
        resolve_numeric_map
        MAP_LOADED=1
      fi
      if [ "$MAP_OK" -eq 1 ]; then
        uuid=$(lookup_minor_uuid "$tok") && RESOLVED="${RESOLVED:+$RESOLVED,}$uuid"
      elif [ "$WARNED_AMBIGUOUS" -eq 0 ]; then
        WARNED_AMBIGUOUS=1
        logger -t nvidia_gpu_exporter "slurm job $JOB_ID: numeric GPU index $tok is ambiguous on this host, use Slurm 25.11+ with AutoDetect=nvml (or AutoDetect=nvidia without MIG) in gres.conf" 2> /dev/null || true
      fi
      ;;
  esac
done

[ -n "$RESOLVED" ] || exit 0

USER_VAL=$(sanitize "${SLURM_JOB_USER:-}")
PART_VAL=$(sanitize "${SLURM_JOB_PARTITION:-}")

umask 022
mkdir -p -- "$DIR" 2> /dev/null || exit 0

TMP="$DIR/.tmp.$JOB_ID.$$"
{
  printf 'job_id=%s\n' "$JOB_ID"
  printf 'job_user=%s\n' "$USER_VAL"
  printf 'job_partition=%s\n' "$PART_VAL"
  printf 'gpus=%s\n' "$RESOLVED"
} > "$TMP" 2> /dev/null || {
  rm -f -- "$TMP" 2> /dev/null
  exit 0
}

chmod 0644 -- "$TMP" 2> /dev/null || true
mv -f -- "$TMP" "$DIR/$JOB_ID.job" 2> /dev/null || rm -f -- "$TMP" 2> /dev/null
exit 0
