package integration_test

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	gpuInfoUUIDRe = regexp.MustCompile(`nvidia_smi_gpu_info\{[^}]*index="1"[^}]*uuid="([^"]+)"`)
	migInfoUUIDRe = regexp.MustCompile(
		`nvidia_smi_mig_info\{[^}]*compute_instance_id="([^"]+)"[^}]*` +
			`gpu_instance_id="([^"]+)"[^}]*mig_uuid="([^"]+)"[^}]*uuid="([^"]+)"`,
	)
)

func TestSlurmJobsIntegrationDemo(t *testing.T) {
	t.Parallel()

	jobsDir := t.TempDir()

	baseURL := startExporter(t,
		"--collect.backend=demo",
		"--collect.slurm-jobs-dir="+jobsDir,
	)

	// Start with an empty directory: metric family is described but emits no job series.
	status, body := httpGet(t, baseURL+"/metrics")
	require.Equal(t, http.StatusOK, status)
	assert.NotContains(t, body, "nvidia_smi_slurm_job_info{")

	gpuMatch := gpuInfoUUIDRe.FindStringSubmatch(body)
	require.NotNil(t, gpuMatch, "demo backend should expose nvidia_smi_gpu_info for index 1")
	gpuUUID := gpuMatch[1]

	// Extract a real MIG UUID from demo's nvidia_smi_mig_info so we test MIG resolution too.
	migMatch := migInfoUUIDRe.FindStringSubmatch(body)
	require.NotNil(t, migMatch, "demo backend should expose nvidia_smi_mig_info")

	wantCI, wantGI, migUUID, migParentUUID := migMatch[1], migMatch[2], migMatch[3], migMatch[4]

	// Write two overlapping jobs on GPU 1 (shared GPU) and one MIG job.
	require.NoError(t, os.WriteFile(filepath.Join(jobsDir, "1001.job"),
		[]byte("job_id=1001\njob_user=alice\njob_partition=gpu\ngpus=GPU-"+gpuUUID+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(jobsDir, "1002.job"),
		[]byte("job_id=1002\njob_user=bob\njob_partition=shared\ngpus=GPU-"+gpuUUID+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(jobsDir, "1003.job"),
		[]byte("job_id=1003\njob_user=carol\njob_partition=mig\ngpus=MIG-"+migUUID+"\n"), 0o600))

	status, body = httpGet(t, baseURL+"/metrics")
	require.Equal(t, http.StatusOK, status)

	assert.Contains(t, body,
		`nvidia_smi_slurm_job_info{compute_instance_id="",gpu_instance_id="",`+
			`job_id="1001",job_partition="gpu",job_user="alice",uuid="`+gpuUUID+`"} 1`)
	assert.Contains(t, body,
		`nvidia_smi_slurm_job_info{compute_instance_id="",gpu_instance_id="",`+
			`job_id="1002",job_partition="shared",job_user="bob",uuid="`+gpuUUID+`"} 1`)
	assert.Contains(t, body,
		`nvidia_smi_slurm_job_info{compute_instance_id="`+wantCI+
			`",gpu_instance_id="`+wantGI+
			`",job_id="1003",job_partition="mig",job_user="carol",uuid="`+migParentUUID+`"} 1`)

	// Remove job 1002 and verify 1001 and 1003 remain intact.
	require.NoError(t, os.Remove(filepath.Join(jobsDir, "1002.job")))

	status, body = httpGet(t, baseURL+"/metrics")
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, `job_id="1001"`)
	assert.NotContains(t, body, `job_id="1002"`)
	assert.Contains(t, body, `job_id="1003"`)
}

func TestSlurmJobsDisabledByDefault(t *testing.T) {
	t.Parallel()

	baseURL := startExporter(t, "--collect.backend=demo")

	status, body := httpGet(t, baseURL+"/metrics")
	require.Equal(t, http.StatusOK, status)
	assert.NotContains(t, body, "nvidia_smi_slurm_job_info")
}

func TestSlurmJobsCachedMode(t *testing.T) {
	t.Parallel()

	jobsDir := filepath.Join(t.TempDir(), "not-created-yet")

	baseURL := startExporter(t,
		"--collect.backend=demo",
		"--collect.interval=50ms",
		"--collect.slurm-jobs-dir="+jobsDir,
	)

	var gpuUUID string

	// Missing directory before first job must not fail collection.
	require.Eventually(t, func() bool {
		status, body := httpGet(t, baseURL+"/metrics")
		if status != http.StatusOK || !strings.Contains(body, "nvidia_smi_last_collect_success 1") {
			return false
		}

		if match := gpuInfoUUIDRe.FindStringSubmatch(body); match != nil {
			gpuUUID = match[1]

			return true
		}

		return false
	}, 5*time.Second, 25*time.Millisecond)

	// Create the directory and job file so the cached collector picks it up automatically.
	require.NoError(t, os.MkdirAll(jobsDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(jobsDir, "777.job"),
		[]byte("job_id=777\njob_user=alice\njob_partition=batch\ngpus=GPU-"+gpuUUID+"\n"), 0o600))

	require.Eventually(t, func() bool {
		status, body := httpGet(t, baseURL+"/metrics")

		return status == http.StatusOK && strings.Contains(body, `job_id="777"`)
	}, 5*time.Second, 25*time.Millisecond)
}
