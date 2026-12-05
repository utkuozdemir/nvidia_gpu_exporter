//go:build unix

package integration_test

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var gpu0InfoUUIDRe = regexp.MustCompile(`nvidia_smi_gpu_info\{[^}]*index="0"[^}]*uuid="([^"]+)"`)

//nolint:funlen // end-to-end multi-case hook scenario
func TestSlurmHooksIntegrationDemo(t *testing.T) {
	t.Parallel()

	prologPath, err := filepath.Abs(filepath.Join("..", "..", "install", "slurm", "prolog.sh"))
	require.NoError(t, err)

	epilogPath, err := filepath.Abs(filepath.Join("..", "..", "install", "slurm", "epilog.sh"))
	require.NoError(t, err)

	jobsDir := t.TempDir()
	baseURL := startExporter(t,
		"--collect.backend=demo",
		"--collect.slurm-jobs-dir="+jobsDir,
	)

	status, body := httpGet(t, baseURL+"/metrics")
	require.Equal(t, http.StatusOK, status)

	gpu0Match := gpu0InfoUUIDRe.FindStringSubmatch(body)
	require.NotNil(t, gpu0Match, "demo backend should expose gpu index 0")

	gpu1Match := gpuInfoUUIDRe.FindStringSubmatch(body)
	require.NotNil(t, gpu1Match, "demo backend should expose gpu index 1")

	migMatch := migInfoUUIDRe.FindStringSubmatch(body)
	require.NotNil(t, migMatch, "demo backend should expose nvidia_smi_mig_info")

	gpu0UUID, gpu1UUID := gpu0Match[1], gpu1Match[1]
	wantCI, wantGI, migUUID, migParentUUID := migMatch[1], migMatch[2], migMatch[3], migMatch[4]

	procMatch := writeFakeProcGPUs(t, [][3]string{
		{"0000:01:00.0", "0", "GPU-" + gpu0UUID},
		{"0000:02:00.0", "1", "GPU-" + gpu1UUID},
	})
	procMismatch := writeFakeProcGPUs(t, [][3]string{
		{"0000:01:00.0", "1", "GPU-" + gpu0UUID},
		{"0000:02:00.0", "2", "GPU-" + gpu1UUID},
	})

	// 1. UUID and MIG passthrough with an empty PATH.
	runSlurmHook(t, prologPath,
		"NVIDIA_GPU_EXPORTER_SLURM_DIR="+jobsDir,
		"NVIDIA_PROC_GPUS_DIR="+filepath.Join(t.TempDir(), "missing"),
		"SLURM_JOB_ID=2001", "SLURM_JOB_USER=alice", "SLURM_JOB_PARTITION=gpu",
		"CUDA_VISIBLE_DEVICES=GPU-"+gpu0UUID+",MIG-"+migUUID,
	)

	// 2. Cgroup-remapped CUDA_VISIBLE_DEVICES=0 with global SLURM_JOB_GPUS=1.
	runSlurmHook(t, prologPath,
		"NVIDIA_GPU_EXPORTER_SLURM_DIR="+jobsDir,
		"NVIDIA_PROC_GPUS_DIR="+procMatch,
		"SLURM_JOB_ID=2002", "SLURM_JOB_USER=bob", "SLURM_JOB_PARTITION=batch",
		"CUDA_VISIBLE_DEVICES=0", "SLURM_JOB_GPUS=1",
	)

	// 3. Second concurrent job on GPU 1 (shared GPU).
	runSlurmHook(t, prologPath,
		"NVIDIA_GPU_EXPORTER_SLURM_DIR="+jobsDir,
		"NVIDIA_PROC_GPUS_DIR="+procMatch,
		"SLURM_JOB_ID=2003", "SLURM_JOB_USER=carol", "SLURM_JOB_PARTITION=shared",
		"CUDA_VISIBLE_DEVICES=GPU-"+gpu1UUID,
	)

	// 4. Ambiguous minor vs PCI order: must exit 0 and write no file.
	runSlurmHook(t, prologPath,
		"NVIDIA_GPU_EXPORTER_SLURM_DIR="+jobsDir,
		"NVIDIA_PROC_GPUS_DIR="+procMismatch,
		"SLURM_JOB_ID=2004", "SLURM_JOB_USER=dave", "SLURM_JOB_PARTITION=gpu",
		"SLURM_JOB_GPUS=0",
	)

	// 5. CPU-only job (NoDevFiles): must exit 0 and write no file.
	runSlurmHook(t, prologPath,
		"NVIDIA_GPU_EXPORTER_SLURM_DIR="+jobsDir,
		"NVIDIA_PROC_GPUS_DIR="+procMatch,
		"SLURM_JOB_ID=2005", "SLURM_JOB_USER=eve", "SLURM_JOB_PARTITION=cpu",
		"CUDA_VISIBLE_DEVICES=NoDevFiles",
	)

	// 6. Unwritable target path (regular file, fails even as root): must exit 0.
	blockedPath := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blockedPath, []byte("x"), 0o600))
	runSlurmHook(t, prologPath,
		"NVIDIA_GPU_EXPORTER_SLURM_DIR="+blockedPath,
		"SLURM_JOB_ID=2006", "SLURM_JOB_USER=frank", "SLURM_JOB_PARTITION=gpu",
		"CUDA_VISIBLE_DEVICES=GPU-"+gpu0UUID,
	)

	status, body = httpGet(t, baseURL+"/metrics")
	require.Equal(t, http.StatusOK, status)

	assert.Contains(t, body,
		`nvidia_smi_slurm_job_info{compute_instance_id="",gpu_instance_id="",`+
			`job_id="2001",job_partition="gpu",job_user="alice",uuid="`+gpu0UUID+`"} 1`)
	assert.Contains(t, body,
		`nvidia_smi_slurm_job_info{compute_instance_id="`+wantCI+
			`",gpu_instance_id="`+wantGI+
			`",job_id="2001",job_partition="gpu",job_user="alice",uuid="`+migParentUUID+`"} 1`)
	assert.Contains(t, body,
		`nvidia_smi_slurm_job_info{compute_instance_id="",gpu_instance_id="",`+
			`job_id="2002",job_partition="batch",job_user="bob",uuid="`+gpu1UUID+`"} 1`)
	assert.Contains(t, body,
		`nvidia_smi_slurm_job_info{compute_instance_id="",gpu_instance_id="",`+
			`job_id="2003",job_partition="shared",job_user="carol",uuid="`+gpu1UUID+`"} 1`)
	assert.NotContains(t, body, `job_id="2004"`)
	assert.NotContains(t, body, `job_id="2005"`)
	assert.NotContains(t, body, `job_id="2006"`)

	// 7. Epilog removes only job 2003, leaving 2001 and 2002 intact.
	runSlurmHook(t, epilogPath,
		"NVIDIA_GPU_EXPORTER_SLURM_DIR="+jobsDir,
		"SLURM_JOB_ID=2003",
	)

	status, body = httpGet(t, baseURL+"/metrics")
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, `job_id="2001"`)
	assert.Contains(t, body, `job_id="2002"`)
	assert.NotContains(t, body, `job_id="2003"`)
}

func runSlurmHook(t *testing.T, script string, env ...string) {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "/bin/sh", script)
	// Deliberately omit PATH to match Slurm's hook environment.
	cmd.Env = env

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "hook %s failed: %s", script, string(out))
}

func writeFakeProcGPUs(t *testing.T, entries [][3]string) string {
	t.Helper()

	root := t.TempDir()
	for _, entry := range entries {
		dir := filepath.Join(root, entry[0])
		require.NoError(t, os.MkdirAll(dir, 0o750))

		content := fmt.Sprintf("Device Minor: \t %s\nGPU UUID: \t %s\n", entry[1], entry[2])
		require.NoError(t, os.WriteFile(filepath.Join(dir, "information"), []byte(content), 0o600))
	}

	return root
}
