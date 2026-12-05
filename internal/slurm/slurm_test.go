package slurm_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neilotoole/slogt/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvidiasmi"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/slurm"
)

func sampleTable() *nvidiasmi.Table {
	row := func(uuid string) nvidiasmi.Row {
		return nvidiasmi.Row{
			QFieldToCells: map[nvidiasmi.QField]nvidiasmi.Cell{
				nvidiasmi.UUIDQField: {RawValue: uuid},
			},
		}
	}

	return &nvidiasmi.Table{
		Rows: []nvidiasmi.Row{
			row("GPU-11111111-1111-1111-1111-111111111111"),
			row("GPU-22222222-2222-2222-2222-222222222222"),
			row("[N/A]"),
		},
	}
}

func sampleMIGs() []collect.MIGInstance {
	return []collect.MIGInstance{
		{
			ParentUUID:        "11111111-1111-1111-1111-111111111111",
			UUID:              "aaaa1111-aaaa-1111-aaaa-111111111111",
			GPUInstanceID:     "1",
			ComputeInstanceID: "0",
			Profile:           "3g.71gb",
		},
	}
}

//nolint:funlen // table-driven parser cases
func TestParseJobFile(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		filename string
		content  string
		want     slurm.JobRecord
		wantErr  string
	}{
		{
			name:     "valid complete record",
			filename: "12345.job",
			content:  "job_id=12345\njob_user=alice\njob_partition=gpu\ngpus=GPU-1111,GPU-2222\n",
			want: slurm.JobRecord{
				JobID:        "12345",
				JobUser:      "alice",
				JobPartition: "gpu",
				GPUs:         []string{"GPU-1111", "GPU-2222"},
			},
		},
		{
			name:     "crlf comments unknown keys and omitted job_id",
			filename: "99.job",
			content: "# comment\r\njob_user = bob\r\njob_partition = batch\r\n" +
				"future_key = ignored\r\ngpus = GPU-abc, MIG-def\r\n",
			want: slurm.JobRecord{
				JobID:        "99",
				JobUser:      "bob",
				JobPartition: "batch",
				GPUs:         []string{"GPU-abc", "MIG-def"},
			},
		},
		{
			name:     "NoDevFiles ignored",
			filename: "7.job",
			content:  "job_user=alice\ngpus=NoDevFiles\n",
			want: slurm.JobRecord{
				JobID:   "7",
				JobUser: "alice",
			},
		},
		{
			name:     "bad filename suffix",
			filename: "123.txt",
			content:  "gpus=GPU-1111\n",
			wantErr:  "must end with .job",
		},
		{
			name:     "non-numeric filename stem",
			filename: "abc.job",
			content:  "gpus=GPU-1111\n",
			wantErr:  "numeric job id",
		},
		{
			name:     "mismatched job_id",
			filename: "100.job",
			content:  "job_id=200\ngpus=GPU-1111\n",
			wantErr:  "does not match filename id",
		},
		{
			name:     "malformed line without equals",
			filename: "100.job",
			content:  "not a key value\n",
			wantErr:  "malformed line",
		},
		{
			name:     "oversized file",
			filename: "100.job",
			content:  "job_user=" + strings.Repeat("a", 5000) + "\n",
			wantErr:  "exceeds",
		},
		{
			name:     "control character in user",
			filename: "100.job",
			content:  "job_user=al\x00ice\ngpus=GPU-1111\n",
			wantErr:  "control character",
		},
		{
			name:     "invalid utf8 in partition",
			filename: "100.job",
			content:  "job_partition=\xff\xfe\ngpus=GPU-1111\n",
			wantErr:  "valid UTF-8",
		},
		{
			name:     "too many gpu tokens",
			filename: "100.job",
			content:  "gpus=" + strings.Repeat("GPU-1,", 130) + "\n",
			wantErr:  "more than 128 GPU tokens",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := slurm.ParseJobFile(testCase.filename, strings.NewReader(testCase.content))
			if testCase.wantErr != "" {
				require.ErrorContains(t, err, testCase.wantErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, testCase.want, got)
		})
	}
}

func TestReaderResolvesGPUAndMIGUUIDs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	writeFile(t, dir, "101.job", "job_id=101\njob_user=alice\njob_partition=gpu\n"+
		"gpus=GPU-11111111-1111-1111-1111-111111111111,22222222-2222-2222-2222-222222222222\n")
	writeFile(t, dir, "102.job", "job_id=102\njob_user=carol\njob_partition=mig\n"+
		"gpus=MIG-aaaa1111-aaaa-1111-aaaa-111111111111\n")
	// Duplicate GPU UUIDs in one file must deduplicate to a single series.
	writeFile(t, dir, "103.job", "job_id=103\njob_user=dave\njob_partition=dup\n"+
		"gpus=GPU-11111111-1111-1111-1111-111111111111,11111111-1111-1111-1111-111111111111\n")
	// Numeric tokens and absent sentinels must NOT match.
	writeFile(t, dir, "104.job", "job_id=104\njob_user=eve\njob_partition=bad\ngpus=0,[N/A]\n")
	// Dotfiles, non-.job files, subdirectories, and malformed files are ignored/skipped safely.
	writeFile(t, dir, ".tmp.105.123", "job_id=105\ngpus=GPU-11111111-1111-1111-1111-111111111111\n")
	writeFile(t, dir, "notes.txt", "gpus=GPU-11111111-1111-1111-1111-111111111111\n")
	writeFile(t, dir, "999.job", "broken line without equals\n")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "888.job"), 0o750))

	reader := slurm.NewReader(dir, slogt.New(t))
	got := reader.Read(t.Context(), sampleTable(), sampleMIGs())

	want := []collect.SlurmJob{
		{
			UUID:         "11111111-1111-1111-1111-111111111111",
			JobID:        "101",
			JobUser:      "alice",
			JobPartition: "gpu",
		},
		{
			UUID:         "22222222-2222-2222-2222-222222222222",
			JobID:        "101",
			JobUser:      "alice",
			JobPartition: "gpu",
		},
		{
			UUID:              "11111111-1111-1111-1111-111111111111",
			GPUInstanceID:     "1",
			ComputeInstanceID: "0",
			JobID:             "102",
			JobUser:           "carol",
			JobPartition:      "mig",
		},
		{
			UUID:         "11111111-1111-1111-1111-111111111111",
			JobID:        "103",
			JobUser:      "dave",
			JobPartition: "dup",
		},
	}

	assert.Equal(t, want, got)
}

func TestReaderMissingDirAndUnknownTokens(t *testing.T) {
	t.Parallel()

	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	reader := slurm.NewReader(missingDir, slog.New(slog.DiscardHandler))
	assert.Empty(t, reader.Read(t.Context(), sampleTable(), nil))

	dir := t.TempDir()
	writeFile(t, dir, "55.job", "job_id=55\njob_user=alice\ngpus=0,GPU-deadbeef,MIG-missing\n")

	reader = slurm.NewReader(dir, slog.New(slog.DiscardHandler))
	assert.Empty(t, reader.Read(t.Context(), sampleTable(), sampleMIGs()))
}

func TestReaderCancelledContextAndNilTable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, dir, "1.job", "gpus=GPU-11111111-1111-1111-1111-111111111111\n")

	reader := slurm.NewReader(dir, slog.New(slog.DiscardHandler))

	assert.Nil(t, reader.Read(t.Context(), nil, nil))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.Nil(t, reader.Read(ctx, sampleTable(), nil))
}

func TestReaderSkipsSymlinks(t *testing.T) {
	t.Parallel()

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.job")
	require.NoError(t, os.WriteFile(outsideFile,
		[]byte("job_id=77\njob_user=eve\ngpus=GPU-11111111-1111-1111-1111-111111111111\n"), 0o600))

	dir := t.TempDir()
	if err := os.Symlink(outsideFile, filepath.Join(dir, "77.job")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	writeFile(t, dir, "78.job", "job_id=78\njob_user=alice\ngpus=GPU-11111111-1111-1111-1111-111111111111\n")

	reader := slurm.NewReader(dir, slog.New(slog.DiscardHandler))
	got := reader.Read(t.Context(), sampleTable(), nil)

	require.Len(t, got, 1)
	assert.Equal(t, "78", got[0].JobID)
}

func TestReaderSharedGPUAndJobRemoval(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, dir, "201.job",
		"job_id=201\njob_user=alice\njob_partition=shared\ngpus=GPU-11111111-1111-1111-1111-111111111111\n")
	writeFile(t, dir, "202.job",
		"job_id=202\njob_user=bob\njob_partition=shared\ngpus=GPU-11111111-1111-1111-1111-111111111111\n")

	reader := slurm.NewReader(dir, slog.New(slog.DiscardHandler))
	got := reader.Read(t.Context(), sampleTable(), nil)
	require.Len(t, got, 2)
	assert.Equal(t, "201", got[0].JobID)
	assert.Equal(t, "202", got[1].JobID)

	// Removing the short job leaves the long job intact on the shared GPU.
	require.NoError(t, os.Remove(filepath.Join(dir, "202.job")))

	got = reader.Read(t.Context(), sampleTable(), nil)
	require.Len(t, got, 1)
	assert.Equal(t, "201", got[0].JobID)
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()

	err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
	require.NoError(t, err, "write %s", name)
}
