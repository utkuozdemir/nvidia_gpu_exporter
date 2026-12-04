//go:build linux && cgo

package nvmlnative

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvmlnative/nvml"
)

func uint32ValueBytes(v uint32) [8]byte {
	var out [8]byte

	binary.LittleEndian.PutUint32(out[:], v)

	return out
}

func newVGPUTestBackend(
	t *testing.T,
	dev *mock.Device,
	ops vgpuOps,
	missingSymbols ...string,
) *Backend {
	t.Helper()

	missing := make(map[string]bool, len(missingSymbols))
	for _, sym := range missingSymbols {
		missing[sym] = true
	}

	fake := &fakeAPI{devices: []nvml.Device{dev}}
	api := fake.api()
	api.lookupSymbol = func(name string) error {
		if missing[name] {
			return errors.New("missing symbol: " + name)
		}

		return nil
	}

	backend := newTestBackend(t, fake)
	backend.api = api
	backend.refreshAvailability()
	backend.vgpu = ops
	t.Cleanup(backend.Close)

	return backend
}

func testVGPUDevice(mode nvml.GpuVirtualizationMode, active []nvml.VgpuInstance) *mock.Device {
	dev := identityDevice()
	dev.GetVirtualizationModeFunc = func() (nvml.GpuVirtualizationMode, nvml.Return) {
		return mode, nvml.SUCCESS
	}
	dev.GetActiveVgpusFunc = func() ([]nvml.VgpuInstance, nvml.Return) {
		return active, nvml.SUCCESS
	}
	dev.GetVgpuUtilizationFunc = func(uint64) (nvml.ValueType, []nvml.VgpuInstanceUtilizationSample, nvml.Return) {
		return 0, nil, nvml.ERROR_NOT_SUPPORTED
	}

	return dev
}

func hostVGPUExtras(uuid string) collect.Extras {
	return collect.Extras{
		VirtualizationModes: []collect.VirtualizationMode{{UUID: uuid, Mode: virtualizationModeHostVGPU}},
	}
}

func TestVGPUNonHostSkipsActiveCall(t *testing.T) {
	t.Parallel()

	called := false
	dev := testVGPUDevice(0, nil)
	dev.GetActiveVgpusFunc = func() ([]nvml.VgpuInstance, nvml.Return) {
		called = true

		return nil, nvml.SUCCESS
	}

	backend := newVGPUTestBackend(t, dev, vgpuOps{})
	extras := collect.Extras{
		VirtualizationModes: []collect.VirtualizationMode{{UUID: "gpu-0", Mode: 0}},
	}

	require.True(t, backend.collectVGPU(guardedDevice{dev: dev, avail: backend.avail.Load()}, "gpu-0", &extras))
	assert.False(t, called)
	assert.Empty(t, extras.VGPUCapacity)
	assert.Empty(t, extras.VGPUInstances)
}

func makeTwoTestVGPUs() (*mock.VgpuInstance, *mock.VgpuInstance) {
	type1 := &mock.VgpuTypeId{
		GetNameFunc:            func() (string, nvml.Return) { return "NVIDIA L4-12Q", nvml.SUCCESS },
		GetFramebufferSizeFunc: func() (uint64, nvml.Return) { return 12 << 30, nvml.SUCCESS },
	}
	inst1 := &mock.VgpuInstance{
		GetUUIDFunc: func() (string, nvml.Return) { return "VGPU-UUID-1", nvml.SUCCESS },
		GetVmIDFunc: func() (string, nvml.VgpuVmIdType, nvml.Return) {
			return "VM-UUID-1", nvml.VGPU_VM_ID_UUID, nvml.SUCCESS
		},
		GetTypeFunc:    func() (nvml.VgpuTypeId, nvml.Return) { return type1, nvml.SUCCESS },
		GetFbUsageFunc: func() (uint64, nvml.Return) { return 4 << 30, nvml.SUCCESS },
		GetLicenseInfoFunc: func() (nvml.VgpuLicenseInfo, nvml.Return) {
			return nvml.VgpuLicenseInfo{IsLicensed: 1}, nvml.SUCCESS
		},
	}
	inst2 := &mock.VgpuInstance{
		GetUUIDFunc: func() (string, nvml.Return) { return "VGPU-UUID-2", nvml.SUCCESS },
		GetVmIDFunc: func() (string, nvml.VgpuVmIdType, nvml.Return) {
			return "42", nvml.VGPU_VM_ID_DOMAIN_ID, nvml.SUCCESS
		},
		GetTypeFunc:    func() (nvml.VgpuTypeId, nvml.Return) { return type1, nvml.SUCCESS },
		GetFbUsageFunc: func() (uint64, nvml.Return) { return 0, nvml.SUCCESS },
		GetLicenseInfoFunc: func() (nvml.VgpuLicenseInfo, nvml.Return) {
			return nvml.VgpuLicenseInfo{}, nvml.ERROR_DRIVER_NOT_LOADED
		},
	}

	return inst1, inst2
}

func TestVGPUTwoInstancesAndReversedSamples(t *testing.T) {
	t.Parallel()

	inst1, inst2 := makeTwoTestVGPUs()
	ids := map[nvml.VgpuInstance]uint32{inst1: 101, inst2: 202}
	dev := testVGPUDevice(virtualizationModeHostVGPU, []nvml.VgpuInstance{inst1, inst2})

	backend := newVGPUTestBackend(t, dev, vgpuOps{
		instID: func(inst nvml.VgpuInstance) (uint32, bool) {
			id, ok := ids[inst]

			return id, ok
		},
		utilInfo: func(device, uint64) (uint32, []nvml.VgpuInstanceUtilization, nvml.Return) {
			// deliberately reverse order to prove ID join rather than positional join
			return uint32(nvml.VALUE_TYPE_UNSIGNED_INT), []nvml.VgpuInstanceUtilization{
				{
					VgpuInstance: 202,
					SmUtil:       uint32ValueBytes(0),
					MemUtil:      uint32ValueBytes(100),
					EncUtil:      uint32ValueBytes(101),        // out of range -> omitted
					DecUtil:      uint32ValueBytes(0xFFFFFFFF), // sentinel -> omitted
					JpgUtil:      uint32ValueBytes(10),
					OfaUtil:      uint32ValueBytes(20),
				},
				{
					VgpuInstance: 101,
					SmUtil:       uint32ValueBytes(75),
					MemUtil:      uint32ValueBytes(50),
					EncUtil:      uint32ValueBytes(25),
					DecUtil:      uint32ValueBytes(5),
					JpgUtil:      uint32ValueBytes(0),
					OfaUtil:      uint32ValueBytes(0),
				},
			}, nvml.SUCCESS
		},
	})

	extras := hostVGPUExtras("gpu-0")

	require.True(t, backend.collectVGPU(guardedDevice{dev: dev, avail: backend.avail.Load()}, "gpu-0", &extras))
	require.Len(t, extras.VGPUCapacity, 1)
	assert.Equal(t, uint64(2), extras.VGPUCapacity[0].Instances)
	require.Len(t, extras.VGPUInstances, 2)

	assertTwoVGPUInstances(t, extras.VGPUInstances[0], extras.VGPUInstances[1])
	assert.True(t, backend.genLive.Load(), "guest ERROR_DRIVER_NOT_LOADED must not tear down host NVML")
}

func assertTwoVGPUInstances(t *testing.T, first, second collect.VGPUInstance) {
	t.Helper()

	assert.Equal(t, "vgpu-uuid-1", first.UUID)
	assert.Equal(t, "vm-uuid-1", first.VMID)
	assert.Equal(t, "NVIDIA L4-12Q", first.Type)
	require.NotNil(t, first.Licensed)
	assert.True(t, *first.Licensed)
	require.NotNil(t, first.Utilization)
	assert.InDelta(t, 0.75, *first.Utilization.GPURatio, 1e-9)
	assert.InDelta(t, 0.50, *first.Utilization.MemoryRatio, 1e-9)
	assert.InDelta(t, 0.25, *first.Utilization.EncoderRatio, 1e-9)
	assert.InDelta(t, 0.05, *first.Utilization.DecoderRatio, 1e-9)
	assert.InDelta(t, 0.0, *first.Utilization.JPEGRatio, 1e-9)
	assert.InDelta(t, 0.0, *first.Utilization.OFARatio, 1e-9)

	assert.Equal(t, "vgpu-uuid-2", second.UUID)
	assert.Equal(t, "42", second.VMID)
	assert.Nil(t, second.Licensed)
	require.NotNil(t, second.Utilization)
	assert.InDelta(t, 0.0, *second.Utilization.GPURatio, 1e-9)
	assert.InDelta(t, 1.0, *second.Utilization.MemoryRatio, 1e-9)
	assert.Nil(t, second.Utilization.EncoderRatio)
	assert.Nil(t, second.Utilization.DecoderRatio)
	assert.InDelta(t, 0.10, *second.Utilization.JPEGRatio, 1e-9)
	assert.InDelta(t, 0.20, *second.Utilization.OFARatio, 1e-9)
}

func TestVGPUMetadataFailureKeepsNumericMetrics(t *testing.T) {
	t.Parallel()

	badType := &mock.VgpuTypeId{
		GetNameFunc:            func() (string, nvml.Return) { return "", nvml.ERROR_UNKNOWN },
		GetFramebufferSizeFunc: func() (uint64, nvml.Return) { return 8 << 30, nvml.SUCCESS },
	}
	inst := &mock.VgpuInstance{
		GetUUIDFunc:    func() (string, nvml.Return) { return "vgpu-1", nvml.SUCCESS },
		GetVmIDFunc:    func() (string, nvml.VgpuVmIdType, nvml.Return) { return "", 0, nvml.ERROR_UNKNOWN },
		GetTypeFunc:    func() (nvml.VgpuTypeId, nvml.Return) { return badType, nvml.SUCCESS },
		GetFbUsageFunc: func() (uint64, nvml.Return) { return 2 << 30, nvml.SUCCESS },
		GetLicenseInfoFunc: func() (nvml.VgpuLicenseInfo, nvml.Return) {
			return nvml.VgpuLicenseInfo{IsLicensed: 0}, nvml.SUCCESS
		},
	}

	dev := testVGPUDevice(virtualizationModeHostVGPU, []nvml.VgpuInstance{inst})
	backend := newVGPUTestBackend(t, dev, vgpuOps{
		instID: func(nvml.VgpuInstance) (uint32, bool) { return 7, true },
		utilInfo: func(device, uint64) (uint32, []nvml.VgpuInstanceUtilization, nvml.Return) {
			return 0, nil, nvml.ERROR_FUNCTION_NOT_FOUND
		},
	})

	dev.GetVgpuUtilizationFunc = func(uint64) (nvml.ValueType, []nvml.VgpuInstanceUtilizationSample, nvml.Return) {
		return nvml.VALUE_TYPE_UNSIGNED_INT, []nvml.VgpuInstanceUtilizationSample{
			{VgpuInstance: 7, SmUtil: nvml.Value(uint32ValueBytes(40))},
		}, nvml.SUCCESS
	}

	extras := hostVGPUExtras("gpu-0")

	require.True(t, backend.collectVGPU(guardedDevice{dev: dev, avail: backend.avail.Load()}, "gpu-0", &extras))
	require.Len(t, extras.VGPUInstances, 1)

	got := extras.VGPUInstances[0]
	assert.Empty(t, got.VMID)
	assert.Empty(t, got.Type)
	require.NotNil(t, got.MemoryTotal)
	assert.Equal(t, uint64(8<<30), *got.MemoryTotal)
	require.NotNil(t, got.MemoryUsed)
	assert.Equal(t, uint64(2<<30), *got.MemoryUsed)
	require.NotNil(t, got.Licensed)
	assert.False(t, *got.Licensed)
	require.NotNil(t, got.Utilization)
	assert.InDelta(t, 0.40, *got.Utilization.GPURatio, 1e-9)
	assert.Nil(t, got.Utilization.JPEGRatio)
}

func TestVGPUQueryFuncActiveAndEmptyHost(t *testing.T) {
	t.Parallel()

	inst1, _ := makeTwoTestVGPUs()
	dev := testVGPUDevice(virtualizationModeHostVGPU, []nvml.VgpuInstance{inst1})
	backend := newVGPUTestBackend(t, dev, vgpuOps{
		instID: func(nvml.VgpuInstance) (uint32, bool) { return 101, true },
		utilInfo: func(device, uint64) (uint32, []nvml.VgpuInstanceUtilization, nvml.Return) {
			return uint32(nvml.VALUE_TYPE_UNSIGNED_INT), []nvml.VgpuInstanceUtilization{
				{VgpuInstance: 101, SmUtil: uint32ValueBytes(55)},
			}, nvml.SUCCESS
		},
	})

	query := backend.QueryFunc(resolveFields(t, "uuid"), CollectOptions{
		VirtualizationMode: true,
		VGPU:               true,
	})

	reading, code, err := query(context.Background())
	require.NoError(t, err)
	assert.Zero(t, code)
	require.Len(t, reading.Extras.VGPUCapacity, 1)
	assert.Equal(t, uint64(1), reading.Extras.VGPUCapacity[0].Instances)
	require.Len(t, reading.Extras.VGPUInstances, 1)
	assert.Equal(t, "vgpu-uuid-1", reading.Extras.VGPUInstances[0].UUID)

	// empty host GPU must still emit vgpu_instances = 0
	dev.GetActiveVgpusFunc = func() ([]nvml.VgpuInstance, nvml.Return) {
		return nil, nvml.SUCCESS
	}

	reading, code, err = query(context.Background())
	require.NoError(t, err)
	assert.Zero(t, code)
	require.Len(t, reading.Extras.VGPUCapacity, 1)
	assert.Zero(t, reading.Extras.VGPUCapacity[0].Instances)
	assert.Empty(t, reading.Extras.VGPUInstances)
}

func TestVGPUR470SymbolFallbackAndNotFoundAndLost(t *testing.T) {
	t.Parallel()

	inst1, _ := makeTwoTestVGPUs()
	inst1.GetLicenseInfoFunc = nil
	inst1.GetLicenseStatusFunc = func() (int, nvml.Return) { return 0, nvml.SUCCESS }

	goneInst := &mock.VgpuInstance{
		GetUUIDFunc:    func() (string, nvml.Return) { return "vgpu-gone", nvml.SUCCESS },
		GetVmIDFunc:    func() (string, nvml.VgpuVmIdType, nvml.Return) { return "", 0, nvml.ERROR_NOT_FOUND },
		GetTypeFunc:    func() (nvml.VgpuTypeId, nvml.Return) { return nil, nvml.ERROR_NOT_FOUND },
		GetFbUsageFunc: func() (uint64, nvml.Return) { return 0, nvml.ERROR_NOT_FOUND },
	}

	dev := testVGPUDevice(virtualizationModeHostVGPU, []nvml.VgpuInstance{inst1, goneInst})
	dev.GetVgpuUtilizationFunc = func(uint64) (nvml.ValueType, []nvml.VgpuInstanceUtilizationSample, nvml.Return) {
		return nvml.VALUE_TYPE_UNSIGNED_INT, []nvml.VgpuInstanceUtilizationSample{
			{VgpuInstance: 101, SmUtil: nvml.Value(uint32ValueBytes(30))},
		}, nvml.SUCCESS
	}

	backend := newVGPUTestBackend(t, dev, vgpuOps{
		instID: func(inst nvml.VgpuInstance) (uint32, bool) {
			if inst == inst1 {
				return 101, true
			}

			return 999, true
		},
	}, symVGPUUtilInfo, symVGPUInstanceLicV2, symVGPUInstanceLic)

	extras := hostVGPUExtras("GPU-ABC")
	require.True(t, backend.collectVGPU(guardedDevice{dev: dev, avail: backend.avail.Load()}, "GPU-ABC", &extras))
	require.Len(t, extras.VGPUInstances, 1)
	require.NotNil(t, extras.VGPUInstances[0].Licensed)
	assert.False(t, *extras.VGPUInstances[0].Licensed)
	require.NotNil(t, extras.VGPUInstances[0].Utilization)
	assert.InDelta(t, 0.30, *extras.VGPUInstances[0].Utilization.GPURatio, 1e-9)

	// lifecycle error from GetActiveVgpus tears down NVML
	dev.GetActiveVgpusFunc = func() ([]nvml.VgpuInstance, nvml.Return) {
		return nil, nvml.ERROR_GPU_IS_LOST
	}
	assert.False(t, backend.collectVGPU(guardedDevice{dev: dev, avail: backend.avail.Load()}, "GPU-ABC", &extras))
	assert.False(t, backend.genLive.Load())
}
