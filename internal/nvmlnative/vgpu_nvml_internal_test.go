//go:build linux && cgo

package nvmlnative

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/neilotoole/slogt/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thejerf/slogassert"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
	binding "github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvmlnative/nvml"
)

const (
	testGPUUUID = "11111111-2222-3333-4444-555555555555"

	vgpuBusyID  = uint32(1001)
	vgpuQuietID = uint32(1002)

	vgpuTypeHalfID = uint32(1155)
	vgpuTypeFullID = uint32(1156)
	vgpuTypeHalf   = "NVIDIA L40S-24Q"
	vgpuTypeFull   = "NVIDIA L40S-48Q"

	vgpuHalfFbSize = uint64(24) << 30
	vgpuFullFbSize = uint64(48) << 30
)

type fakeVGPUInstance struct {
	uuid     string
	uuidRet  nvml.Return
	vmID     string
	vmIDType uint32
	vmRet    nvml.Return
	mdev     string
	typeID   uint32
	fbUsed   uint64
	fbRet    nvml.Return
	licensed bool
	licRet   nvml.Return
}

type fakeVGPUType struct {
	name         string
	fbSize       uint64
	maxInstances uint32
}

// fakeVGPU plays the host vGPU seam for one hypervisor GPU and counts every
// call, so tests can tell both what was read and what was left alone.
type fakeVGPU struct {
	ids       []uint32
	instances map[uint32]fakeVGPUInstance
	types     map[uint32]fakeVGPUType
	valueType uint32
	samples   []binding.VgpuInstanceUtilization
	utilRet   nvml.Return
	// utilInfoRet, when set, fails only the newer utilization entry point
	utilInfoRet nvml.Return
	// typeMaxRet, when set, fails the per-type instance limit read
	typeMaxRet nvml.Return
	// typeNameRet, when set, fails the type name read
	typeNameRet nvml.Return
	lastSeen    uint64
	calls       map[string]int
}

// u32Value encodes an unsigned int the way the driver's value union holds it.
func u32Value(value uint32) [8]byte {
	var out [8]byte

	binary.LittleEndian.PutUint32(out[:], value)

	return out
}

// newFakeVGPU is a host GPU with two vGPUs of the half-size type: a busy one,
// and one whose guest has no driver loaded, for which the driver holds
// identity and memory but no utilization sample.
func newFakeVGPU(now time.Time) *fakeVGPU {
	return &fakeVGPU{
		ids: []uint32{vgpuBusyID, vgpuQuietID},
		instances: map[uint32]fakeVGPUInstance{
			vgpuBusyID: {
				uuid: "AAAAAAAA-0000-0000-0000-000000000001", vmID: "BBBBBBBB-0000-0000-0000-000000000001",
				vmIDType: binding.VgpuVMIDTypeUUID, mdev: "cccccccc-0000-0000-0000-000000000001",
				typeID: vgpuTypeHalfID, fbUsed: 18 << 30, licensed: true,
			},
			vgpuQuietID: {
				uuid: "aaaaaaaa-0000-0000-0000-000000000002", vmID: "bbbbbbbb-0000-0000-0000-000000000002",
				vmIDType: binding.VgpuVMIDTypeUUID, mdev: "cccccccc-0000-0000-0000-000000000002",
				typeID: vgpuTypeHalfID, fbUsed: 0,
				// what the driver answers for a guest that runs no NVIDIA
				// driver: the return describes the guest, not this host
				licRet: nvml.ERROR_DRIVER_NOT_LOADED,
			},
		},
		types: map[uint32]fakeVGPUType{
			vgpuTypeHalfID: {name: vgpuTypeHalf, fbSize: vgpuHalfFbSize, maxInstances: 2},
			vgpuTypeFullID: {name: vgpuTypeFull, fbSize: vgpuFullFbSize, maxInstances: 1},
		},
		valueType: uint32(nvml.VALUE_TYPE_UNSIGNED_INT),
		samples: []binding.VgpuInstanceUtilization{{
			VgpuInstance: vgpuBusyID,
			TimeStamp:    uint64(now.UnixMicro()),
			SmUtil:       u32Value(84),
			MemUtil:      u32Value(76),
			EncUtil:      u32Value(0),
			DecUtil:      u32Value(0),
			JpgUtil:      u32Value(3),
			OfaUtil:      u32Value(0),
		}},
		calls: map[string]int{},
	}
}

// install wires the fake over the seam's host vGPU entry points.
//
//nolint:funlen // one closure per seam entry point
func (f *fakeVGPU) install(api *nvmlAPI) {
	count := func(name string) { f.calls[name]++ }

	api.deviceGetActiveVgpus = func(nvml.Device) ([]uint32, nvml.Return) {
		count("active")

		return f.ids, nvml.SUCCESS
	}
	api.deviceGetVgpuInstancesUtilizationInfo = func(
		_ nvml.Device, lastSeen uint64,
	) (uint32, []binding.VgpuInstanceUtilization, nvml.Return) {
		count("utilization-info")

		f.lastSeen = lastSeen

		if f.utilInfoRet != nvml.SUCCESS {
			return 0, nil, f.utilInfoRet
		}

		if f.utilRet != nvml.SUCCESS {
			return 0, nil, f.utilRet
		}

		return f.valueType, f.samples, nvml.SUCCESS
	}
	api.deviceGetVgpuUtilization = func(
		_ nvml.Device, lastSeen uint64,
	) (uint32, []binding.VgpuInstanceUtilization, nvml.Return) {
		count("utilization")

		f.lastSeen = lastSeen

		if f.utilRet != nvml.SUCCESS {
			return 0, nil, f.utilRet
		}

		return f.valueType, f.samples, nvml.SUCCESS
	}
	api.vgpuInstanceGetUUID = func(id uint32) (string, nvml.Return) {
		count("uuid")

		return f.instances[id].uuid, f.instances[id].uuidRet
	}
	api.vgpuInstanceGetVMID = func(id uint32) (string, uint32, nvml.Return) {
		count("vm-id")

		return f.instances[id].vmID, f.instances[id].vmIDType, f.instances[id].vmRet
	}
	api.vgpuInstanceGetMdevUUID = func(id uint32) (string, nvml.Return) {
		count("mdev")

		return f.instances[id].mdev, nvml.SUCCESS
	}
	api.vgpuInstanceGetType = func(id uint32) (uint32, nvml.Return) {
		count("type")

		return f.instances[id].typeID, nvml.SUCCESS
	}
	api.vgpuInstanceGetFbUsage = func(id uint32) (uint64, nvml.Return) {
		count("fb-usage")

		return f.instances[id].fbUsed, f.instances[id].fbRet
	}
	api.vgpuInstanceGetLicenseInfo = func(id uint32) (binding.VgpuLicenseInfo, nvml.Return) {
		count("license")

		return binding.VgpuLicenseInfo{IsLicensed: f.instances[id].licensed}, f.instances[id].licRet
	}
	api.vgpuTypeGetName = func(id uint32) (string, nvml.Return) {
		count("type-name")

		return f.types[id].name, f.typeNameRet
	}
	api.vgpuTypeGetFramebufferSize = func(id uint32) (uint64, nvml.Return) {
		count("type-fb-size")

		return f.types[id].fbSize, nvml.SUCCESS
	}
	api.vgpuTypeGetMaxInstances = func(_ nvml.Device, id uint32) (uint32, nvml.Return) {
		count("type-max")

		return f.types[id].maxInstances, f.typeMaxRet
	}
}

// totalCalls sums every host vGPU seam call the fake served.
func (f *fakeVGPU) totalCalls() int {
	total := 0
	for _, calls := range f.calls {
		total += calls
	}

	return total
}

// vgpuDevice is a device reporting the given virtualization mode.
func vgpuDevice(mode nvml.GpuVirtualizationMode) *mock.Device {
	dev := identityDevice()
	dev.GetPowerUsageFunc = func() (uint32, nvml.Return) { return 50000, nvml.SUCCESS }
	dev.GetVirtualizationModeFunc = func() (nvml.GpuVirtualizationMode, nvml.Return) {
		return mode, nvml.SUCCESS
	}

	return dev
}

// vgpuBackend builds a backend over one device with the fake vGPU seam
// installed and the clock pinned to now. missing lists the driver exports to
// report as absent.
func vgpuBackend(
	t *testing.T,
	dev *mock.Device,
	fake *fakeVGPU,
	now time.Time,
	logger *slog.Logger,
	missing ...string,
) *Backend {
	t.Helper()

	api := (&fakeAPI{devices: []nvml.Device{dev}}).api()
	fake.install(&api)

	api.lookupSymbol = func(name string) error {
		if slices.Contains(missing, name) {
			return errors.New("symbol not found")
		}

		return nil
	}

	backend, err := newWithAPI(api, logger)
	require.NoError(t, err)

	backend.now = func() time.Time { return now }

	return backend
}

// collectVGPUExtras runs one collection with the vGPU family and the
// virtualization mode gauge on, as the exporter does.
func collectVGPUExtras(t *testing.T, backend *Backend) collect.Extras {
	t.Helper()

	opts := CollectOptions{VirtualizationMode: true, VGPU: true}

	reading, _, err := backend.QueryFunc(resolveFields(t, "power.draw"), opts)(t.Context())
	require.NoError(t, err)

	return reading.Extras
}

func instanceByID(t *testing.T, extras collect.Extras, id string) collect.VGPUInstance {
	t.Helper()

	for _, instance := range extras.VGPUInstances {
		if instance.ID == id {
			return instance
		}
	}

	require.Failf(t, "vGPU instance not collected", "id %s", id)

	return collect.VGPUInstance{}
}

func TestCollectVGPUOnHost(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slogt.New(t))

	extras := collectVGPUExtras(t, backend)

	require.Len(t, extras.VGPUInstances, 2)

	busy := instanceByID(t, extras, "1001")
	assert.Equal(t, testGPUUUID, busy.ParentUUID)
	// every uuid is rendered lowercase, like the GPU's own
	assert.Equal(t, "aaaaaaaa-0000-0000-0000-000000000001", busy.UUID)
	assert.Equal(t, "bbbbbbbb-0000-0000-0000-000000000001", busy.VMUUID)
	assert.Equal(t, "cccccccc-0000-0000-0000-000000000001", busy.MdevUUID)
	assert.Equal(t, vgpuTypeHalf, busy.Type)
	require.NotNil(t, busy.MemoryTotal)
	assert.Equal(t, vgpuHalfFbSize, *busy.MemoryTotal)
	require.NotNil(t, busy.MemoryUsed)
	assert.Equal(t, uint64(18<<30), *busy.MemoryUsed)
	require.NotNil(t, busy.Licensed)
	assert.True(t, *busy.Licensed)

	require.NotNil(t, busy.Utilization)
	assert.InDelta(t, 0.84, *busy.Utilization.GPURatio, 1e-9)
	assert.InDelta(t, 0.76, *busy.Utilization.MemoryRatio, 1e-9)
	assert.InDelta(t, 0, *busy.Utilization.EncoderRatio, 1e-9)
	assert.InDelta(t, 0, *busy.Utilization.DecoderRatio, 1e-9)
	require.NotNil(t, busy.Utilization.JPEGRatio)
	assert.InDelta(t, 0.03, *busy.Utilization.JPEGRatio, 1e-9)
	require.NotNil(t, busy.Utilization.OFARatio)

	// the driverless guest: identity and a real zero of used memory, but no
	// utilization, because the driver holds no sample for it
	quiet := instanceByID(t, extras, "1002")
	assert.Equal(t, "bbbbbbbb-0000-0000-0000-000000000002", quiet.VMUUID)
	require.NotNil(t, quiet.MemoryUsed)
	assert.Zero(t, *quiet.MemoryUsed)
	assert.Nil(t, quiet.Utilization)
	assert.Nil(t, quiet.Licensed, "a guest without a driver has no license state, not an unlicensed one")

	// the lookback is stateless: samples newer than now minus the window
	assert.Equal(t, uint64(now.Add(-vgpuUtilLookback).UnixMicro()), fake.lastSeen)
	assert.Equal(t, 1, fake.calls["utilization-info"])
	assert.Zero(t, fake.calls["utilization"], "the older call is only a fallback")
}

func TestCollectVGPUCapacity(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slogt.New(t))

	extras := collectVGPUExtras(t, backend)

	require.Len(t, extras.VGPUCapacity, 1)

	capacity := extras.VGPUCapacity[0]
	assert.Equal(t, testGPUUUID, capacity.UUID)
	assert.Equal(t, uint64(2), capacity.Instances)

	// the type limit travels with the vGPUs of that type
	for _, id := range []string{"1001", "1002"} {
		instance := instanceByID(t, extras, id)
		require.NotNil(t, instance.TypeMaxInstances)
		assert.Equal(t, uint64(2), *instance.TypeMaxInstances)
	}
}

func TestCollectVGPUEmptyHostReportsZeroInstances(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)
	fake.ids = nil

	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slogt.New(t))

	extras := collectVGPUExtras(t, backend)

	assert.Empty(t, extras.VGPUInstances)
	require.Len(t, extras.VGPUCapacity, 1)
	assert.Zero(t, extras.VGPUCapacity[0].Instances)

	assert.Zero(t, fake.calls["utilization-info"], "no vGPU, no utilization to ask for")
	assert.Zero(t, fake.calls["type-name"], "no vGPU, no vGPU type to read")
}

func TestCollectVGPUSkipsGPUsOutsideHostMode(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)

	// none, passthrough, vGPU guest and host vSGA: none of them is a vGPU host
	for _, mode := range []nvml.GpuVirtualizationMode{0, 1, 2, 4} {
		fake := newFakeVGPU(now)
		backend := vgpuBackend(t, vgpuDevice(mode), fake, now, slogt.New(t))

		extras := collectVGPUExtras(t, backend)

		assert.Empty(t, extras.VGPUInstances, "mode %d", mode)
		assert.Empty(t, extras.VGPUCapacity, "mode %d", mode)
		assert.Zero(t, fake.totalCalls(), "mode %d must make no host vGPU call", mode)
	}
}

func TestCollectVGPUReadsTheModeItselfWhenTheGaugeIsOff(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slogt.New(t))

	reading, _, err := backend.QueryFunc(resolveFields(t, "power.draw"), CollectOptions{VGPU: true})(t.Context())
	require.NoError(t, err)

	assert.Empty(t, reading.Extras.VirtualizationModes)
	assert.Len(t, reading.Extras.VGPUInstances, 2)
}

func TestCollectVGPUMakesNoCallWithoutItsExports(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)

	// a host in vGPU mode whose driver library lacks every vGPU export:
	// calling any of them would crash the process
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slogt.New(t),
		symVGPUActive, symVGPUUtilization, symVGPUUtilInfo,
		symVGPUInstanceVMID, symVGPUInstanceUUID, symVGPUInstanceMdev, symVGPUInstanceType,
		symVGPUInstanceFb, symVGPUInstanceLic, symVGPUTypeName, symVGPUTypeFbSize, symVGPUTypeMax)

	extras := collectVGPUExtras(t, backend)

	assert.Empty(t, extras.VGPUInstances)
	assert.Empty(t, extras.VGPUCapacity)
	assert.Zero(t, fake.totalCalls())
}

func TestCollectVGPUFallsBackToTheOlderUtilizationCall(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slogt.New(t), symVGPUUtilInfo)

	extras := collectVGPUExtras(t, backend)

	busy := instanceByID(t, extras, "1001")
	require.NotNil(t, busy.Utilization)
	assert.InDelta(t, 0.84, *busy.Utilization.GPURatio, 1e-9)
	// the older call does not report these engines
	assert.Nil(t, busy.Utilization.JPEGRatio)
	assert.Nil(t, busy.Utilization.OFARatio)

	assert.Zero(t, fake.calls["utilization-info"])
	assert.Equal(t, 1, fake.calls["utilization"])
}

func TestCollectVGPUFallsBackWhenTheNewerCallFails(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)

	// the export exists but the driver refuses the call on this GPU: the
	// original entry point may still serve the four classic engines
	for _, ret := range []nvml.Return{nvml.ERROR_NOT_SUPPORTED, nvml.ERROR_ARGUMENT_VERSION_MISMATCH, nvml.ERROR_UNKNOWN} {
		fake := newFakeVGPU(now)
		fake.utilInfoRet = ret

		handler := slogassert.New(t, slog.LevelWarn, nil)
		backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slog.New(handler))

		extras := collectVGPUExtras(t, backend)

		busy := instanceByID(t, extras, "1001")
		require.NotNil(t, busy.Utilization, "ret %v", ret)
		assert.InDelta(t, 0.84, *busy.Utilization.GPURatio, 1e-9)
		assert.Nil(t, busy.Utilization.JPEGRatio)
		assert.Equal(t, 1, fake.calls["utilization"])

		// the fallback served the data, so there is nothing to warn about
		handler.AssertEmpty()
	}
}

func TestCollectVGPUWithoutSamplesKeepsInventory(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)
	// the driver's answer when no vGPU has a sample inside the window
	fake.utilRet = nvml.ERROR_NOT_FOUND

	handler := slogassert.New(t, slog.LevelWarn, nil)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slog.New(handler))

	extras := collectVGPUExtras(t, backend)

	require.Len(t, extras.VGPUInstances, 2)
	assert.Nil(t, instanceByID(t, extras, "1001").Utilization)
	assert.NotNil(t, instanceByID(t, extras, "1001").MemoryUsed)

	// "no samples" is an ordinary state, not a failure worth a warning,
	// and not a reason to ask the older call the same question
	handler.AssertEmpty()
	assert.Zero(t, fake.calls["utilization"])
}

func TestCollectVGPUUnreadableInstanceIsSkipped(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)

	// the vGPU was destroyed between the listing and the read
	gone := fake.instances[vgpuQuietID]
	gone.uuidRet = nvml.ERROR_NOT_FOUND
	fake.instances[vgpuQuietID] = gone

	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slogt.New(t))

	extras := collectVGPUExtras(t, backend)

	require.Len(t, extras.VGPUInstances, 1)
	assert.Equal(t, "1001", extras.VGPUInstances[0].ID)
	// the count is the driver's listing, not what could be read
	assert.Equal(t, uint64(2), extras.VGPUCapacity[0].Instances)
}

func TestCollectVGPUVanishingMidReadIsSkipped(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)

	// the uuid was still readable, then the VM was destroyed: publishing the
	// vGPU now would give it a half-empty identity for one scrape
	gone := fake.instances[vgpuQuietID]
	gone.fbRet = nvml.ERROR_NOT_FOUND
	fake.instances[vgpuQuietID] = gone

	handler := slogassert.New(t, slog.LevelWarn, nil)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slog.New(handler))

	extras := collectVGPUExtras(t, backend)

	require.Len(t, extras.VGPUInstances, 1)
	assert.Equal(t, "1001", extras.VGPUInstances[0].ID)

	// a vGPU going away is ordinary, not worth a warning
	handler.AssertEmpty()
}

func TestCollectVGPUFailedLabelReadSkipsTheInstance(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)

	// an unexpected failure reading a label value: the vGPU must not appear
	// under an empty vm_uuid now and its real one next cycle
	broken := fake.instances[vgpuBusyID]
	broken.vmRet = nvml.ERROR_UNKNOWN
	fake.instances[vgpuBusyID] = broken

	handler := slogassert.New(t, slog.LevelWarn, nil)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slog.New(handler))

	extras := collectVGPUExtras(t, backend)

	require.Len(t, extras.VGPUInstances, 1)
	assert.Equal(t, "1002", extras.VGPUInstances[0].ID)

	collectVGPUExtras(t, backend)
	handler.AssertSomeMessage("cannot read a vGPU VM ID")
	handler.AssertEmpty()

	// once the read recovers, the instance is back under its real identity
	broken.vmRet = nvml.SUCCESS
	fake.instances[vgpuBusyID] = broken

	extras = collectVGPUExtras(t, backend)
	assert.Equal(t, "bbbbbbbb-0000-0000-0000-000000000001", instanceByID(t, extras, "1001").VMUUID)
}

func TestCollectVGPUFailedTypeNameSkipsTheInstance(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)
	// the type name is a label value too: a vGPU must not appear under an
	// empty type now and its real one next cycle
	fake.typeNameRet = nvml.ERROR_UNKNOWN

	handler := slogassert.New(t, slog.LevelWarn, nil)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slog.New(handler))

	extras := collectVGPUExtras(t, backend)

	assert.Empty(t, extras.VGPUInstances)
	// the count is the driver's listing, not what could be read
	assert.Equal(t, uint64(2), extras.VGPUCapacity[0].Instances)

	collectVGPUExtras(t, backend)
	handler.AssertSomeMessage("cannot read a vGPU type name")
	handler.AssertEmpty()

	// once the read recovers, the instances are back under their real type
	fake.typeNameRet = nvml.SUCCESS

	extras = collectVGPUExtras(t, backend)
	require.Len(t, extras.VGPUInstances, 2)
	assert.Equal(t, vgpuTypeHalf, instanceByID(t, extras, "1001").Type)
}

func TestCollectVGPUUnsupportedTypeNameKeepsTheInstance(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)
	// a driver that cannot name a type at all: the label is consistently
	// empty, so the vGPU's other readings are still worth publishing
	fake.typeNameRet = nvml.ERROR_NOT_SUPPORTED

	handler := slogassert.New(t, slog.LevelWarn, nil)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slog.New(handler))

	extras := collectVGPUExtras(t, backend)

	require.Len(t, extras.VGPUInstances, 2)
	assert.Empty(t, instanceByID(t, extras, "1001").Type)
	assert.NotNil(t, instanceByID(t, extras, "1001").MemoryTotal)

	handler.AssertEmpty()
}

func TestCollectVGPUUnsupportedVMIDKeepsTheInstance(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)

	// a driver that cannot name the VM at all: the label is consistently
	// empty, so the vGPU's other readings are still worth publishing
	for id, instance := range fake.instances {
		instance.vmRet = nvml.ERROR_NOT_SUPPORTED
		fake.instances[id] = instance
	}

	handler := slogassert.New(t, slog.LevelWarn, nil)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slog.New(handler))

	extras := collectVGPUExtras(t, backend)

	require.Len(t, extras.VGPUInstances, 2)
	assert.Empty(t, instanceByID(t, extras, "1001").VMUUID)
	assert.NotNil(t, instanceByID(t, extras, "1001").MemoryUsed)

	handler.AssertEmpty()
}

func TestCollectVGPUFailedValueIsAbsentNotZero(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)

	broken := fake.instances[vgpuBusyID]
	broken.fbRet = nvml.ERROR_UNKNOWN
	fake.instances[vgpuBusyID] = broken

	handler := slogassert.New(t, slog.LevelWarn, nil)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slog.New(handler))

	extras := collectVGPUExtras(t, backend)

	busy := instanceByID(t, extras, "1001")
	assert.Nil(t, busy.MemoryUsed, "an unreadable value must not be published as zero")
	assert.NotNil(t, busy.MemoryTotal)
	assert.NotNil(t, busy.Utilization)

	// an unexpected failure is visible, once
	collectVGPUExtras(t, backend)
	handler.AssertSomeMessage("cannot read a vGPU framebuffer usage")
	handler.AssertEmpty()
}

func TestCollectVGPULifecycleErrorStaysSoftAndMarksLost(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)

	lost := fake.instances[vgpuBusyID]
	lost.fbRet = nvml.ERROR_GPU_IS_LOST
	fake.instances[vgpuBusyID] = lost

	dev := vgpuDevice(virtualizationModeHostVGPU)
	fakeNVML := &fakeAPI{devices: []nvml.Device{dev}}
	api := fakeNVML.api()
	fake.install(&api)

	backend, err := newWithAPI(api, slogt.New(t))
	require.NoError(t, err)

	backend.now = func() time.Time { return now }

	// the cycle stays green, but the lifecycle-class return marks the
	// backend for re-initialization and drops what the type cache held
	extras := collectVGPUExtras(t, backend)
	assert.Empty(t, extras.VGPUInstances)
	assert.Empty(t, backend.vgpuTypes)

	lost.fbRet = nvml.SUCCESS
	fake.instances[vgpuBusyID] = lost

	extras = collectVGPUExtras(t, backend)
	assert.Equal(t, int64(2), fakeNVML.inits.Load(), "the next cycle must re-initialize NVML")
	assert.Len(t, extras.VGPUInstances, 2)
}

// TestCollectVGPUDriverlessGuestDoesNotResetNVML pins the one host vGPU return
// that must never reach the generic failure path. The license call answers
// ERROR_DRIVER_NOT_LOADED for a guest that runs no NVIDIA driver, and the same
// code from a device call means this host's driver is gone: treated alike,
// one idle guest would make the exporter tear NVML down on every cycle.
func TestCollectVGPUDriverlessGuestDoesNotResetNVML(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)

	fakeNVML := &fakeAPI{devices: []nvml.Device{vgpuDevice(virtualizationModeHostVGPU)}}
	api := fakeNVML.api()
	fake.install(&api)

	handler := slogassert.New(t, slog.LevelWarn, nil)
	backend, err := newWithAPI(api, slog.New(handler))
	require.NoError(t, err)

	backend.now = func() time.Time { return now }

	for range 3 {
		extras := collectVGPUExtras(t, backend)

		// the driverless guest is still served, without a license series
		require.Len(t, extras.VGPUInstances, 2)
		assert.Nil(t, instanceByID(t, extras, "1002").Licensed)
		assert.NotNil(t, instanceByID(t, extras, "1002").MemoryUsed)
	}

	assert.Equal(t, int64(1), fakeNVML.inits.Load(), "a driverless guest must not re-initialize NVML")
	assert.Zero(t, fakeNVML.shutdowns.Load())
	assert.Equal(t, 6, fake.calls["license"])

	// nor is it worth a warning: it is an ordinary state of a guest
	handler.AssertEmpty()
}

func TestCollectVGPUUnlicensedGuestReportsFalse(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)

	unlicensed := fake.instances[vgpuBusyID]
	unlicensed.licensed = false
	fake.instances[vgpuBusyID] = unlicensed

	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slogt.New(t))

	extras := collectVGPUExtras(t, backend)

	licensed := instanceByID(t, extras, "1001").Licensed
	require.NotNil(t, licensed, "a guest with a driver and no license is a real zero")
	assert.False(t, *licensed)
}

func TestCollectVGPUWithoutTheLicenseExport(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)

	// drivers older than R525 do not export the call
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slogt.New(t), symVGPUInstanceLic)

	extras := collectVGPUExtras(t, backend)

	require.Len(t, extras.VGPUInstances, 2)
	assert.Nil(t, instanceByID(t, extras, "1001").Licensed)
	assert.Zero(t, fake.calls["license"])
}

func TestCollectVGPUDomainIDLeavesVMUUIDEmpty(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)

	for id, instance := range fake.instances {
		instance.vmID = "42"
		instance.vmIDType = binding.VgpuVMIDTypeDomainID
		fake.instances[id] = instance
	}

	handler := slogassert.New(t, slog.LevelWarn, nil)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slog.New(handler))

	extras := collectVGPUExtras(t, backend)

	require.Len(t, extras.VGPUInstances, 2)

	for _, instance := range extras.VGPUInstances {
		assert.Empty(t, instance.VMUUID, "a domain id must not be published as a uuid")
	}

	// said once, however many vGPUs and cycles
	collectVGPUExtras(t, backend)
	handler.AssertSomeMessage("the driver identifies vGPU VMs by something other than a uuid, " +
		"leaving the vm_uuid label empty")
	handler.AssertEmpty()
}

func TestCollectVGPUTypesAreReadOncePerGeneration(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slogt.New(t))

	for range 3 {
		extras := collectVGPUExtras(t, backend)
		assert.Equal(t, vgpuTypeHalf, instanceByID(t, extras, "1001").Type)
	}

	// the one type in use is read once across three cycles and two
	// instances, and the type nothing uses is never read
	assert.Equal(t, 1, fake.calls["type-name"])
	assert.Equal(t, 1, fake.calls["type-fb-size"])
	assert.Equal(t, 1, fake.calls["type-max"])
	// the live readings are still taken every cycle
	assert.Equal(t, 3, fake.calls["active"])
	assert.Equal(t, 6, fake.calls["fb-usage"])
}

func TestCollectVGPUTypeCacheSettlesOnAnUnsupportedProperty(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)
	// a driver that never serves the instance limit: that answer is final,
	// so the type's other properties must still be read only once
	fake.typeMaxRet = nvml.ERROR_NOT_SUPPORTED

	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slogt.New(t))

	for range 3 {
		extras := collectVGPUExtras(t, backend)
		assert.Nil(t, instanceByID(t, extras, "1001").TypeMaxInstances)
		assert.NotNil(t, instanceByID(t, extras, "1001").MemoryTotal)
	}

	assert.Equal(t, 1, fake.calls["type-name"])
	assert.Equal(t, 1, fake.calls["type-max"])
}

func TestCollectVGPUTypeCacheRetriesAfterAFailedRead(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)
	// an unexpected failure may clear up: the gap must not be frozen
	fake.typeMaxRet = nvml.ERROR_UNKNOWN

	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slogt.New(t))

	extras := collectVGPUExtras(t, backend)
	assert.Nil(t, instanceByID(t, extras, "1001").TypeMaxInstances)

	fake.typeMaxRet = nvml.SUCCESS

	extras = collectVGPUExtras(t, backend)
	require.NotNil(t, instanceByID(t, extras, "1001").TypeMaxInstances)
	assert.Equal(t, uint64(2), *instanceByID(t, extras, "1001").TypeMaxInstances)
}

func TestCollectVGPUEmptyVMIDDoesNotWarn(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fake := newFakeVGPU(now)

	for id, instance := range fake.instances {
		instance.vmID = ""
		instance.vmIDType = binding.VgpuVMIDTypeDomainID
		fake.instances[id] = instance
	}

	handler := slogassert.New(t, slog.LevelWarn, nil)
	backend := vgpuBackend(t, vgpuDevice(virtualizationModeHostVGPU), fake, now, slog.New(handler))

	extras := collectVGPUExtras(t, backend)

	require.Len(t, extras.VGPUInstances, 2)
	assert.Empty(t, extras.VGPUInstances[0].VMUUID)

	// nothing was reported, so nothing is being withheld
	handler.AssertEmpty()
}

func TestBuildVGPUUtilizationKeepsTheNewestSample(t *testing.T) {
	t.Parallel()

	backend := &Backend{logger: slogt.New(t)}

	samples := []binding.VgpuInstanceUtilization{
		{VgpuInstance: 7, TimeStamp: 200, SmUtil: u32Value(50)},
		{VgpuInstance: 7, TimeStamp: 100, SmUtil: u32Value(10)},
		{VgpuInstance: 8, TimeStamp: 100, SmUtil: u32Value(100)},
	}

	out := backend.buildVGPUUtilization(uint32(nvml.VALUE_TYPE_UNSIGNED_INT), samples, false)

	require.Len(t, out, 2)
	assert.InDelta(t, 0.5, *out[7].GPURatio, 1e-9)
	assert.InDelta(t, 1, *out[8].GPURatio, 1e-9)
}

func TestBuildVGPUUtilizationLeavesOutValuesThatAreNotAPercentage(t *testing.T) {
	t.Parallel()

	backend := &Backend{logger: slogt.New(t)}

	f64Value := func(value float64) [8]byte {
		var out [8]byte

		binary.LittleEndian.PutUint64(out[:], math.Float64bits(value))

		return out
	}

	samples := []binding.VgpuInstanceUtilization{{
		VgpuInstance: 7,
		TimeStamp:    1,
		SmUtil:       f64Value(math.NaN()),
		MemUtil:      f64Value(math.Inf(1)),
		EncUtil:      f64Value(-1),
		DecUtil:      f64Value(42),
	}}

	out := backend.buildVGPUUtilization(uint32(nvml.VALUE_TYPE_DOUBLE), samples, false)

	require.Len(t, out, 1)
	assert.Nil(t, out[7].GPURatio, "a NaN is not a reading")
	assert.Nil(t, out[7].MemoryRatio, "an infinity is not a reading")
	assert.Nil(t, out[7].EncoderRatio, "a negative value is not a reading")
	require.NotNil(t, out[7].DecoderRatio)
	assert.InDelta(t, 0.42, *out[7].DecoderRatio, 1e-9)
}

func TestBuildVGPUUtilizationRefusesAnUnknownValueType(t *testing.T) {
	t.Parallel()

	handler := slogassert.New(t, slog.LevelWarn, nil)
	backend := &Backend{logger: slog.New(handler)}

	samples := []binding.VgpuInstanceUtilization{{VgpuInstance: 7, TimeStamp: 1, SmUtil: u32Value(50)}}

	// a value type from a newer driver: no reading, never a guess
	assert.Empty(t, backend.buildVGPUUtilization(99, samples, true))
	assert.Empty(t, backend.buildVGPUUtilization(99, samples, true))

	handler.AssertSomeMessage("cannot decode the vGPU utilization values")
	handler.AssertEmpty()
}

func TestNormalizeVGPUUUID(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "abcdef01-0000", normalizeVGPUUUID("  ABCDEF01-0000 "))
	assert.Empty(t, normalizeVGPUUUID(strings.Repeat(" ", 3)))
}
