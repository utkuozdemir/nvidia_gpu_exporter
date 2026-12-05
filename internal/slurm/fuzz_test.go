package slurm_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/slurm"
)

func FuzzParseJobFile(f *testing.F) {
	f.Add("12345.job", "job_id=12345\njob_user=alice\njob_partition=gpu\ngpus=GPU-1111,GPU-2222\n")
	f.Add("1.job", "job_user=bob\ngpus=GPU-1234,MIG-5678\n")
	f.Add("42.job", "# comment\r\ngpus=NoDevFiles\r\n")
	f.Add("bad.job", "gpus=0\n")
	f.Add("99.job", "job_id=100\ngpus=0\n")

	f.Fuzz(func(t *testing.T, filename, content string) {
		rec, err := slurm.ParseJobFile(filename, strings.NewReader(content))
		if err != nil {
			return
		}

		assertValidJobID(t, rec.JobID)
		assertCleanLabel(t, rec.JobUser)
		assertCleanLabel(t, rec.JobPartition)

		if len(rec.GPUs) > 128 {
			t.Fatalf("GPU token count %d exceeded limit", len(rec.GPUs))
		}

		for _, tok := range rec.GPUs {
			if tok == "" {
				t.Fatal("empty GPU token in parsed record")
			}

			assertCleanLabel(t, tok)
		}
	})
}

func assertValidJobID(t *testing.T, jobID string) {
	t.Helper()

	if jobID == "" || len(jobID) > 20 {
		t.Fatalf("unexpected JobID length: %q", jobID)
	}

	for idx := range len(jobID) {
		if jobID[idx] < '0' || jobID[idx] > '9' {
			t.Fatalf("non-digit JobID: %q", jobID)
		}
	}
}

func assertCleanLabel(t *testing.T, val string) {
	t.Helper()

	if len(val) > 256 {
		t.Fatalf("label exceeded max length: %d", len(val))
	}

	if !utf8.ValidString(val) {
		t.Fatalf("label is not valid UTF-8: %q", val)
	}

	for _, ch := range val {
		if ch < 0x20 || ch == 0x7f {
			t.Fatalf("label contains control char: %q", val)
		}
	}
}
