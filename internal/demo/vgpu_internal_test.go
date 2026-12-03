package demo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
)

const vgpuHostDoc = `extras:
  vgpu:
    - gpu: 1
      type: NVIDIA L40S-24Q
      instances:
        - {busy: true}
        - {}
    - gpu: 5
      type: NVIDIA L40S-24Q
      instances: [{}]
`

//nolint:funlen // a table of config validation cases, long but flat
func TestParseExtrasVGPUValidation(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name    string
		doc     string
		wantErr string
	}{
		{name: "valid host", doc: vgpuHostDoc},
		{
			name: "empty host is valid",
			doc:  "extras:\n  vgpu:\n    - {gpu: 0, type: NVIDIA L40S-24Q}\n",
		},
		{
			name:    "negative gpu",
			doc:     "extras:\n  vgpu:\n    - {gpu: -1, type: NVIDIA L40S-24Q}\n",
			wantErr: "negative gpu index",
		},
		{
			name: "duplicate gpu",
			doc: "extras:\n  vgpu:\n    - {gpu: 0, type: NVIDIA L40S-24Q}\n" +
				"    - {gpu: 0, type: NVIDIA L40S-48Q}\n",
			wantErr: "duplicate vgpu entry",
		},
		{
			name: "gpu with both mig and vgpu",
			doc: "extras:\n  mig:\n    - {gpu: 0, instances: [{gi: 1, profile: 1g.18gb}]}\n" +
				"  vgpu:\n    - {gpu: 0, type: NVIDIA L40S-24Q}\n",
			wantErr: "both a mig and a vgpu entry",
		},
		{
			name:    "missing type",
			doc:     "extras:\n  vgpu:\n    - {gpu: 0}\n",
			wantErr: "needs a type",
		},
		{
			name:    "type without size token",
			doc:     "extras:\n  vgpu:\n    - {gpu: 0, type: weird}\n",
			wantErr: "carries no size token",
		},
		{
			name: "type without size token but explicit bytes",
			doc:  "extras:\n  vgpu:\n    - {gpu: 0, type: weird, memory-total-bytes: 1024}\n",
		},
		{
			name:    "negative max-instances",
			doc:     "extras:\n  vgpu:\n    - {gpu: 0, type: NVIDIA L40S-24Q, max-instances: -1}\n",
			wantErr: "negative max-instances",
		},
		{
			name:    "more instances than max-instances",
			doc:     "extras:\n  vgpu:\n    - {gpu: 0, type: NVIDIA L40S-24Q, max-instances: 1, instances: [{}, {}]}\n",
			wantErr: "more than max-instances",
		},
		{
			name:    "unknown instance key rejected by the strict decoder",
			doc:     "extras:\n  vgpu:\n    - {gpu: 0, type: NVIDIA L40S-24Q, instances: [{bogus: 1}]}\n",
			wantErr: "bogus",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			_, err := extrasFrom(t, testCase.doc)

			if testCase.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, testCase.wantErr)
			}
		})
	}
}

func TestVGPUDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := extrasFrom(t, vgpuHostDoc)
	require.NoError(t, err)

	assert.Equal(t, uint64(24)<<30, cfg.VGPU[0].MemoryTotalBytes,
		"memory must default to the type name's size token")
	assert.Equal(t, 2, cfg.VGPU[0].MaxInstances, "max-instances must default to the placed instances")

	empty, err := extrasFrom(t, "extras:\n  vgpu:\n    - {gpu: 0, type: NVIDIA L40S-48Q}\n")
	require.NoError(t, err)
	assert.Equal(t, 1, empty.VGPU[0].MaxInstances, "an empty host can still host one")
}

func TestVGPUTypeMemoryBytes(t *testing.T) {
	t.Parallel()

	assert.Equal(t, uint64(24)<<30, vgpuTypeMemoryBytes("NVIDIA L40S-24Q"))
	assert.Equal(t, uint64(1)<<30, vgpuTypeMemoryBytes("NVIDIA L40S-1B"))
	assert.Zero(t, vgpuTypeMemoryBytes("NVIDIA L40S"))
	assert.Zero(t, vgpuTypeMemoryBytes(""))
}

func TestSynthVGPUShape(t *testing.T) {
	t.Parallel()

	seed := int64(1)
	backend := &Backend{rng: newDemoRand(&seed)}

	extras, err := extrasFrom(t, vgpuHostDoc)
	require.NoError(t, err)

	reading := collect.Reading{Extras: collect.Extras{VirtualizationModes: []collect.VirtualizationMode{
		{UUID: "u0", Mode: 0},
		{UUID: "u1", Mode: 0},
	}}}

	backend.synthVGPU([]string{"u0", "u1"}, extras, &reading)

	// gpu 5 is out of range and skipped; gpu 1 hosts two vGPUs
	require.Len(t, reading.Extras.VGPUCapacity, 1)
	require.Len(t, reading.Extras.VGPUInstances, 2)

	capacity := reading.Extras.VGPUCapacity[0]
	assert.Equal(t, "u1", capacity.UUID)
	assert.Equal(t, uint64(2), capacity.Instances)

	busy, idle := reading.Extras.VGPUInstances[0], reading.Extras.VGPUInstances[1]

	require.NotNil(t, busy.TypeMaxInstances)
	assert.Equal(t, uint64(2), *busy.TypeMaxInstances)
	assert.Equal(t, uint64(2), *idle.TypeMaxInstances)

	assert.Equal(t, "u1", busy.ParentUUID)
	assert.Equal(t, "NVIDIA L40S-24Q", busy.Type)
	assert.NotEmpty(t, busy.ID)
	assert.NotEmpty(t, busy.VMUUID)
	assert.NotEmpty(t, busy.MdevUUID)
	require.NotNil(t, busy.Licensed)
	assert.True(t, *busy.Licensed)

	// every identifier is distinct, within a vGPU and between vGPUs
	identifiers := map[string]bool{}
	for _, id := range []string{busy.UUID, busy.VMUUID, busy.MdevUUID, idle.UUID, idle.VMUUID, idle.MdevUUID} {
		identifiers[id] = true
	}

	assert.Len(t, identifiers, 6)
	assert.NotEqual(t, busy.ID, idle.ID)

	// used memory never exceeds the type's framebuffer
	assert.Equal(t, uint64(24)<<30, *busy.MemoryTotal)
	assert.LessOrEqual(t, *busy.MemoryUsed, *busy.MemoryTotal)
	assert.Greater(t, *busy.MemoryUsed, *idle.MemoryUsed)

	// unlike the MIG activity window, the first cycle already serves the
	// driver's latest utilization sample
	require.NotNil(t, busy.Utilization)
	require.NotNil(t, idle.Utilization)
	assert.Greater(t, *busy.Utilization.GPURatio, 0.5)
	assert.Less(t, *idle.Utilization.GPURatio, 0.1)
	assert.NotNil(t, busy.Utilization.JPEGRatio)
	assert.NotNil(t, busy.Utilization.OFARatio)

	// a GPU serving vGPUs reports the host vGPU mode; the other is untouched
	assert.Equal(t, uint32(0), reading.Extras.VirtualizationModes[0].Mode)
	assert.Equal(t, uint32(virtualizationModeHostVGPU), reading.Extras.VirtualizationModes[1].Mode)
}

func TestSynthVGPUIdentityIsStableAcrossCycles(t *testing.T) {
	t.Parallel()

	seed := int64(1)
	backend := &Backend{rng: newDemoRand(&seed)}

	extras, err := extrasFrom(t, vgpuHostDoc)
	require.NoError(t, err)

	var first, second collect.Reading

	backend.synthVGPU([]string{"u0", "u1"}, extras, &first)
	backend.synthVGPU([]string{"u0", "u1"}, extras, &second)

	require.Len(t, second.Extras.VGPUInstances, 2)

	for idx := range first.Extras.VGPUInstances {
		before, after := first.Extras.VGPUInstances[idx], second.Extras.VGPUInstances[idx]

		assert.Equal(t, before.UUID, after.UUID)
		assert.Equal(t, before.ID, after.ID)
		assert.Equal(t, before.VMUUID, after.VMUUID)
	}
}

func TestSynthVGPUEmptyHost(t *testing.T) {
	t.Parallel()

	seed := int64(1)
	backend := &Backend{rng: newDemoRand(&seed)}

	extras, err := extrasFrom(t, "extras:\n  vgpu:\n    - {gpu: 0, type: NVIDIA L40S-24Q, max-instances: 2}\n")
	require.NoError(t, err)

	var reading collect.Reading

	backend.synthVGPU([]string{"u0"}, extras, &reading)

	assert.Empty(t, reading.Extras.VGPUInstances)
	require.Len(t, reading.Extras.VGPUCapacity, 1)
	assert.Zero(t, reading.Extras.VGPUCapacity[0].Instances)
}

func TestReconcileRejectsOutOfRangeVGPUIndex(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "demo.yaml")
	doc := "gpus: 2\nextras:\n  vgpu:\n    - {gpu: 5, type: NVIDIA L40S-24Q}\n"
	require.NoError(t, os.WriteFile(path, []byte(doc), 0o600))

	_, err := New(testSource(), path, testLogger())
	require.ErrorContains(t, err, "out of range")
}
