//go:build unix

package slurm_test

import (
	"log/slog"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/slurm"
)

func TestReaderSkipsFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "42.job")
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))
	writeFile(t, dir, "43.job", "job_id=43\njob_user=alice\ngpus=GPU-11111111-1111-1111-1111-111111111111\n")

	reader := slurm.NewReader(dir, slog.New(slog.DiscardHandler))
	got := reader.Read(t.Context(), sampleTable(), nil)

	require.Len(t, got, 1)
	assert.Equal(t, "43", got[0].JobID)
}
