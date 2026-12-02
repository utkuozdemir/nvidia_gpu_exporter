package capture_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/capture"
)

var (
	maskedHeaderRe    = regexp.MustCompile(`(?m)^masked:\s*yes\s*$`)
	captureUUIDRe     = regexp.MustCompile(`(?i)\b(?:(?:GPU|MIG|GRID)-)?[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}\b`)
	placeholderUUIDRe = regexp.MustCompile(
		`(?i)^(?:(?:GPU|MIG|GRID)-0{6}[0-9]{2}-0000-0000-0000-0{10}[0-9]{2}|` +
			`(?:0{8}|10000000)-0000-0000-0000-0{8}[0-9]{4})$`,
	)
	vgpuKVLineRe  = regexp.MustCompile(`(?im)^[ \t]*(vm id|vm name)[ \t]*:[ \t]*(.*)$`)
	vmNumericIDRe = regexp.MustCompile(`^10[0-9]{2}$`)
	vmNameRe      = regexp.MustCompile(`^vm-[0-9]+$`)
)

// TestLoadCorpus parses every committed capture and checks the invariants the
// rest of the codebase relies on. New captures are picked up automatically.
func TestLoadCorpus(t *testing.T) {
	t.Parallel()

	paths, err := filepath.Glob(filepath.Join("..", "captures", "*.txt"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)

	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			t.Parallel()

			capt, err := capture.Load(path)
			require.NoError(t, err)

			assert.Contains(t, capt.Header, "collected_at:")
			assert.NotEmpty(t, capt.Sections)

			commandless := 0

			for _, section := range capt.Sections {
				assert.Contains(t, []string{"capabilities", "idle", "load"}, section.State)
				assert.NotEmpty(t, section.Label)

				switch {
				case section.Command == "":
					commandless++
				case section.Label == "nvml-symbols":
					// the driver library's symbol inventory is the one
					// section produced by a binary symbol reader, not nvidia-smi
					assert.True(t, strings.HasPrefix(section.Command, "readelf") ||
						strings.HasPrefix(section.Command, "nm") ||
						strings.HasPrefix(section.Command, "powershell.exe"),
						"nvml-symbols command %q is not a symbol reader", section.Command)
				default:
					assert.True(t, strings.HasPrefix(section.Command, "nvidia-smi"),
						"command %q does not invoke nvidia-smi", section.Command)
				}
			}

			// the derived query-gpu field list is the only section no single
			// command produced
			assert.Equal(t, 1, commandless)

			helpSection := capt.Find("capabilities", "help-query-gpu")
			require.NotNil(t, helpSection)
			assert.Equal(t, "nvidia-smi --help-query-gpu", helpSection.Command)
			assert.NotEmpty(t, helpSection.Body)

			gpuSection := capt.Find("idle", "query-gpu (csv")
			require.NotNil(t, gpuSection)
			assert.True(t, strings.HasPrefix(gpuSection.Command, "nvidia-smi --query-gpu="))
			assert.True(t, strings.HasSuffix(gpuSection.Command, "--format=csv"))
			require.NotEmpty(t, gpuSection.Body)
			assert.False(t, strings.HasPrefix(gpuSection.Body, "\n"))
			assert.False(t, strings.HasSuffix(gpuSection.Body, "\n"))

			appsSection := capt.Find("idle", "query-compute-apps")
			require.NotNil(t, appsSection)
			assert.Contains(t, appsSection.Command, "--query-compute-apps=")

			checkMaskedUUIDs(t, path, capt.Header)
		})
	}
}

func checkMaskedUUIDs(t *testing.T, path, header string) {
	t.Helper()

	if !maskedHeaderRe.MatchString(header) {
		return
	}

	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	content := string(raw)
	base := filepath.Base(path)

	for _, match := range captureUUIDRe.FindAllString(content, -1) {
		assert.Regexp(t, placeholderUUIDRe, match, "unmasked UUID in %s", base)
	}

	for _, sub := range vgpuKVLineRe.FindAllStringSubmatch(content, -1) {
		checkMaskedVGPUField(t, base, sub[1], strings.TrimSpace(sub[2]))
	}
}

func isAbsentCaptureValue(val string) bool {
	lower := strings.ToLower(val)

	return val == "" || lower == "n/a" || lower == "none" || strings.HasPrefix(val, "[")
}

func checkMaskedVGPUField(t *testing.T, file, key, val string) {
	t.Helper()

	if isAbsentCaptureValue(val) {
		return
	}

	switch strings.ToLower(key) {
	case "vm id":
		assert.True(t, placeholderUUIDRe.MatchString(val) || vmNumericIDRe.MatchString(val),
			"unmasked VM ID %q in %s", val, file)
	case "vm name":
		assert.Regexp(t, vmNameRe, val, "unmasked VM Name in %s", file)
	}
}

func TestCollectScriptMasksVGPU(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("collect.sh test runs on Unix shells")
	}

	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found")
	}

	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("timeout not found")
	}

	fakeBin := t.TempDir()
	outDir := t.TempDir()
	writeFakeVGPUNvidiaSmi(t, fakeBin)

	collectScript, err := filepath.Abs(filepath.Join("..", "captures", "collect.sh"))
	require.NoError(t, err)

	cmd := exec.CommandContext(t.Context(), "bash", collectScript, "--out", outDir)

	cmd.Env = append(os.Environ(),
		"COLLECT_LOOP_SECONDS=1",
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
	)

	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "collect.sh failed: %s", string(output))

	matches, err := filepath.Glob(filepath.Join(outDir, "*.txt"))
	require.NoError(t, err)
	require.Len(t, matches, 1)

	capturePath := matches[0]
	capt, err := capture.Load(capturePath)
	require.NoError(t, err)

	checkMaskedUUIDs(t, capturePath, capt.Header)
	assertVGPUSections(t, capt)
	assertVGPUMaskedContent(t, capturePath)
}

func assertVGPUSections(t *testing.T, capt *capture.Capture) {
	t.Helper()

	required := [][2]string{
		{"capabilities", "vgpu --help"},
		{"capabilities", "vgpu -s -v"},
		{"capabilities", "vgpu -c -v"},
		{"capabilities", "vgpu -m"},
		{"capabilities", "vgpu -sc"},
		{"capabilities", "vgpu -ss"},
		{"capabilities", "vgpu -ghm"},
		{"idle", "vgpu -q"},
		{"idle", "vgpu -es"},
		{"idle", "vgpu -fs"},
		{"idle", "vgpu --query-accounted-apps"},
		{"idle", "vgpu -u"},
		{"idle", "vgpu -p"},
	}

	for _, want := range required {
		sec := capt.Find(want[0], want[1])
		require.NotNilf(t, sec, "missing section %s :: %s", want[0], want[1])
		assert.True(t, strings.HasPrefix(sec.Command, "nvidia-smi "), "unexpected command %q", sec.Command)
	}

	utilSec := capt.Find("idle", "vgpu -u")
	assert.Contains(t, utilSec.Body, "3251634323")
	assert.NotContains(t, utilSec.Body, "exit code: 124")

	procSec := capt.Find("idle", "vgpu -p")
	assert.Contains(t, procSec.Body, "python3")
	assert.NotContains(t, procSec.Body, "exit code: 124")
}

func assertVGPUMaskedContent(t *testing.T, capturePath string) {
	t.Helper()

	raw, err := os.ReadFile(capturePath)
	require.NoError(t, err)

	content := string(raw)

	for _, forbidden := range []string{
		"d471c7f2", "86380ffb", "ee7b7a4b", "a1b2c3d4",
		"instance-00001a4f", "tenant-vm-b", "VM ID                         : 42",
	} {
		assert.NotContains(t, content, forbidden)
	}

	for _, expected := range []string{
		"GRID-00000000-0000-0000-0000-000000000000",
		"10000000-0000-0000-0000-000000000000",
		"10000000-0000-0000-0000-000000000001",
		"10000000-0000-0000-0000-000000000002",
		"VM Name                       : vm-0",
		"VM Name                       : vm-1",
		"VM ID                         : 1000",
	} {
		assert.Contains(t, content, expected)
	}
}

const fakeVGPUNvidiaSmiScript = `#!/usr/bin/env bash
case "$*" in
  "-L")
    echo "GPU 0: NVIDIA L4 (UUID: GPU-99999999-1111-2222-3333-444444444444)"
    ;;
  "--version")
    echo "NVIDIA-SMI version  : 550.90.05"
    ;;
  "--help-query-gpu")
    printf '\n"uuid"\nGPU UUID\n\n"name"\nGPU name\n\n"driver_version"\nDriver version\n\n"serial"\nSerial\n'
    ;;
  "--query-gpu=driver_version --format=csv,noheader")
    echo "550.90.05"
    ;;
  "--query-gpu=name --format=csv,noheader")
    echo "NVIDIA L4"
    ;;
  "--query-gpu=uuid --format=csv,noheader")
    echo "GPU-99999999-1111-2222-3333-444444444444"
    ;;
  "--query-gpu=serial --format=csv,noheader")
    echo "1324567890123"
    ;;
  "--query-gpu="*)
    echo "uuid, name, driver_version, serial"
    echo "GPU-99999999-1111-2222-3333-444444444444, NVIDIA L4, 550.90.05, 1324567890123"
    ;;
  "vgpu -q")
    cat << 'EOF'
GPU 00000000:84:00.0
    Active vGPUs                      : 2
    vGPU ID                           : 3251634323
        VM UUID                       : ee7b7a4b-388a-4357-a425-5318b2c65b3f
        VM Name                       : instance-00001a4f
        vGPU Name                     : NVIDIA L4-8Q
        vGPU Type                     : 842
        vGPU UUID                     : GRID-d471c7f2-0a53-11ec-afd3-38b06df18e37
        MDEV UUID                     : 86380ffb-8f13-4685-9c48-0e0f4e65fb87
        License Status                : Licensed
    vGPU ID                           : 3251634324
        VM ID                         : 42
        VM Name                       : tenant-vm-b
        vGPU Name                     : NVIDIA L4-8Q
        vGPU Type                     : 842
        vGPU uuid                     : a1b2c3d4-1111-2222-3333-444455556666
        MDEV UUID                     : N/A
        License Status                : Unlicensed
EOF
    ;;
  "vgpu -u -l 1")
    echo "# gpu   vgpu      sm    mem    enc    dec"
    echo "  0     3251634323  12     4      0      0"
    sleep 10
    ;;
  "vgpu -p -l 1")
    echo "# GPU   vGPU      PID   Process name              sm    mem    enc    dec"
    echo "  0     3251634323  4122  python3                    5     2      0      0"
    sleep 10
    ;;
  "vgpu -es" | "vgpu -fs")
    echo "ok: $*"
    sleep 10
    ;;
  *)
    echo "ok: $*"
    ;;
esac
`

func writeFakeVGPUNvidiaSmi(t *testing.T, dir string) {
	t.Helper()

	writeExecutableStub(t, filepath.Join(dir, "nvidia-smi"), fakeVGPUNvidiaSmiScript)
}

func writeExecutableStub(t *testing.T, scriptPath, content string) {
	t.Helper()

	err := os.WriteFile(scriptPath, []byte(content), 0o600)
	require.NoError(t, err)

	err = os.Chmod(scriptPath, 0o700)
	require.NoError(t, err)
}

const fakeNonVGPUNvidiaSmiScript = `#!/usr/bin/env bash
case "$*" in
  "-L")
    echo "GPU 0: NVIDIA GeForce RTX 2080 SUPER (UUID: GPU-99999999-1111-2222-3333-444444444444)"
    ;;
  "--help-query-gpu")
    printf '\n"uuid"\nGPU UUID\n\n"name"\nGPU name\n\n"driver_version"\nDriver version\n'
    ;;
  "--query-gpu=driver_version --format=csv,noheader")
    echo "620.73.04"
    ;;
  "--query-gpu=name --format=csv,noheader")
    echo "NVIDIA GeForce RTX 2080 SUPER"
    ;;
  "--query-gpu=uuid --format=csv,noheader")
    echo "GPU-99999999-1111-2222-3333-444444444444"
    ;;
  "--query-gpu="*)
    echo "uuid, name, driver_version"
    echo "GPU-99999999-1111-2222-3333-444444444444, NVIDIA GeForce RTX 2080 SUPER, 620.73.04"
    ;;
  "vgpu -q")
    echo "No supported devices in vGPU mode"
    ;;
  "vgpu -u"* | "vgpu -p"* | "vgpu -es"* | "vgpu -fs"*)
    echo "called: $*" >> "$LOOP_MARKER"
    exit 1
    ;;
  *)
    echo "ok: $*"
    ;;
esac
`

func TestCollectScriptSkipsLoopsOnNonVGPUHost(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("collect.sh test runs on Unix shells")
	}

	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found")
	}

	fakeBin := t.TempDir()
	outDir := t.TempDir()
	markerPath := filepath.Join(outDir, "loop-called")
	writeExecutableStub(t, filepath.Join(fakeBin, "nvidia-smi"), fakeNonVGPUNvidiaSmiScript)

	collectScript, err := filepath.Abs(filepath.Join("..", "captures", "collect.sh"))
	require.NoError(t, err)

	cmd := exec.CommandContext(t.Context(), "bash", collectScript, "--out", outDir)

	cmd.Env = append(os.Environ(),
		"LOOP_MARKER="+markerPath,
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
	)

	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "collect.sh failed: %s", string(output))

	_, statErr := os.Stat(markerPath)
	require.ErrorIs(t, statErr, os.ErrNotExist, "looping vgpu monitor must not run on a non-vGPU host")

	matches, err := filepath.Glob(filepath.Join(outDir, "*.txt"))
	require.NoError(t, err)
	require.Len(t, matches, 1)

	capt, err := capture.Load(matches[0])
	require.NoError(t, err)

	require.NotNil(t, capt.Find("idle", "vgpu -q"))
	assert.Nil(t, capt.Find("idle", "vgpu -u"))
	assert.Nil(t, capt.Find("idle", "vgpu -p"))
	assert.Nil(t, capt.Find("idle", "vgpu -es"))
	assert.Nil(t, capt.Find("idle", "vgpu -fs"))
}

func TestParseErrors(t *testing.T) {
	t.Parallel()

	fence := strings.Repeat("#", 80)

	for _, test := range []struct {
		name    string
		content string
	}{
		{
			name:    "empty",
			content: "",
		},
		{
			name:    "content outside any block",
			content: "loose text\n",
		},
		{
			name:    "unterminated heading",
			content: fence + "\n# idle :: something\n",
		},
		{
			name:    "heading line without comment prefix",
			content: fence + "\n# idle :: something\nnot a comment\n" + fence + "\nbody\n",
		},
		{
			name:    "header only, no sections",
			content: fence + "\n# just a header\n" + fence + "\nmetadata: yes\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			_, err := capture.Parse(test.content)
			require.Error(t, err)
		})
	}
}

func TestParseSection(t *testing.T) {
	t.Parallel()

	fence := strings.Repeat("#", 80)
	content := fence + "\n" +
		"# my header\n" +
		fence + "\n" +
		"collected_at: whenever\n" +
		"\n\n" +
		fence + "\n" +
		"# idle :: query-gpu (csv, what the exporter parses)\n" +
		"# $ nvidia-smi --query-gpu=uuid,name --format=csv \n" +
		fence + "\n" +
		"\n" +
		"uuid, name\n" +
		"gpu-0, some gpu\n" +
		"\n\n" +
		fence + "\n" +
		"# capabilities :: query-gpu field list (derived, used for query-gpu above)\n" +
		fence + "\n" +
		"uuid\nname\n"

	capt, err := capture.Parse(content)
	require.NoError(t, err)

	// CRLF-converted content (a capture that traveled through a Windows
	// checkout or an email attachment) must parse identically
	crlf, err := capture.Parse(strings.ReplaceAll(content, "\n", "\r\n"))
	require.NoError(t, err)
	assert.Equal(t, capt, crlf)

	assert.Equal(t, "collected_at: whenever", capt.Header)
	require.Len(t, capt.Sections, 2)

	section := capt.Find("idle", "query-gpu (csv")
	require.NotNil(t, section)
	assert.Equal(t, "idle", section.State)
	assert.Equal(t, "query-gpu (csv, what the exporter parses)", section.Label)
	assert.Equal(t, "nvidia-smi --query-gpu=uuid,name --format=csv", section.Command)
	assert.Equal(t, "uuid, name\ngpu-0, some gpu", section.Body)

	derived := capt.Find("capabilities", "query-gpu field list")
	require.NotNil(t, derived)
	assert.Empty(t, derived.Command)
	assert.Equal(t, "uuid\nname", derived.Body)

	assert.Nil(t, capt.Find("load", "query-gpu (csv"))
	assert.Nil(t, capt.Find("idle", "nonexistent"))
}
