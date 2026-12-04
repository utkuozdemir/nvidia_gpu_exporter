//go:build linux && cgo

package nvmlnative

import (
	"math"
	"strings"
	"time"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvmlnative/nvml"
)

// virtualizationModeHostVGPU is NVML_GPU_VIRTUALIZATION_MODE_HOST_VGPU: the
// GPU belongs to a hypervisor host that slices it into vGPUs. It is the only
// mode in which the host vGPU entry points have anything to report.
const virtualizationModeHostVGPU = 3

// The driver exports behind the host vGPU path. Each one is probed at
// initialization and checked before its call, because a missing export does
// not answer with an error: the lazily bound call crashes the process.
const (
	symVGPUActive        = "nvmlDeviceGetActiveVgpus"
	symVGPUUtilization   = "nvmlDeviceGetVgpuUtilization"
	symVGPUUtilInfo      = "nvmlDeviceGetVgpuInstancesUtilizationInfo"
	symVGPUInstanceVMID  = "nvmlVgpuInstanceGetVmID"
	symVGPUInstanceUUID  = "nvmlVgpuInstanceGetUUID"
	symVGPUInstanceType  = "nvmlVgpuInstanceGetType"
	symVGPUInstanceFb    = "nvmlVgpuInstanceGetFbUsage"
	symVGPUInstanceLicV2 = "nvmlVgpuInstanceGetLicenseInfo_v2"
	symVGPUInstanceLic   = "nvmlVgpuInstanceGetLicenseInfo"
	symVGPUInstanceLicSt = "nvmlVgpuInstanceGetLicenseStatus"
	symVGPUTypeName      = "nvmlVgpuTypeGetName"
	symVGPUTypeFbSize    = "nvmlVgpuTypeGetFramebufferSize"
)

const (
	vgpuFamily            = "vgpu"
	vgpuInstanceFamily    = "vgpu-instance"
	vgpuUtilizationFamily = "vgpu-utilization"
	vgpuTypesFamily       = "vgpu-types"
)

// vgpuUtilLookback is the stateless lookback window passed to the vGPU
// utilization entry points, mirroring processUtilLookback.
const vgpuUtilLookback = 3 * time.Second

const (
	vgpuPercent   = 100.0
	vgpuValueSize = 8
)

type vgpuOps struct {
	utilInfo func(device, uint64) (uint32, []nvml.VgpuInstanceUtilization, nvml.Return)
	instID   func(nvml.VgpuInstance) (uint32, bool)
}

func (o vgpuOps) getUtilInfo(dev device, lastSeen uint64) (uint32, []nvml.VgpuInstanceUtilization, nvml.Return) {
	if o.utilInfo != nil {
		return o.utilInfo(dev, lastSeen)
	}

	return nvml.DeviceGetVgpuInstancesUtilizationInfo(dev.raw(), lastSeen)
}

func (o vgpuOps) getInstID(inst nvml.VgpuInstance) (uint32, bool) {
	if o.instID != nil {
		return o.instID(inst)
	}

	return nvml.VgpuInstanceID(inst)
}

// collectVGPU appends one hypervisor host GPU's active vGPU count and per-vGPU
// metrics. A GPU that is not in host vGPU mode contributes nothing and costs
// no extra driver call, reusing the mode already collected into extras.
func (b *Backend) collectVGPU(
	dev device,
	uuid string,
	extras *collect.Extras,
) bool {
	if !isVGPUHost(uuid, extras) {
		return true
	}

	avail := b.avail.Load()
	if !avail.has(symVGPUActive) {
		return true
	}

	instances, ret := dev.raw().GetActiveVgpus()
	if ret != nvml.SUCCESS {
		return b.vgpuFailure(vgpuFamily, "cannot list the active vGPUs", ret)
	}

	extras.VGPUCapacity = append(extras.VGPUCapacity, collect.VGPUCapacity{
		UUID:      uuid,
		Instances: uint64(len(instances)),
	})

	if len(instances) == 0 {
		return true
	}

	utilization, ok := b.collectVGPUUtilization(dev, avail)
	if !ok {
		return false
	}

	for _, inst := range instances {
		record, keep, readOK := b.readVGPUInstance(uuid, inst, avail, utilization)
		if !readOK {
			return false
		}

		if keep {
			extras.VGPUInstances = append(extras.VGPUInstances, record)
		}
	}

	return true
}

// isVGPUHost reports whether the GPU is in host vGPU mode (3) from the
// virtualization mode reading already appended for this GPU.
func isVGPUHost(uuid string, extras *collect.Extras) bool {
	last := len(extras.VirtualizationModes) - 1

	return last >= 0 &&
		extras.VirtualizationModes[last].UUID == uuid &&
		extras.VirtualizationModes[last].Mode == virtualizationModeHostVGPU
}

func (b *Backend) vgpuFailure(family, msg string, ret nvml.Return) bool {
	//nolint:exhaustive // every other return is an unexpected failure
	switch ret {
	case nvml.ERROR_NOT_SUPPORTED, nvml.ERROR_FUNCTION_NOT_FOUND, nvml.ERROR_NOT_FOUND:
		return true
	default:
		return b.extrasFailure(family, msg, ret)
	}
}

// handleVGPUOptionalError handles non-SUCCESS returns from optional vGPU
// getters. ERROR_NOT_FOUND means the instance disappeared mid-scrape and is
// skipped. Other unexpected errors are logged once and abort extras only on
// lifecycle failures.
func (b *Backend) handleVGPUOptionalError(family, msg string, ret nvml.Return) (bool, bool) {
	//nolint:exhaustive // every other return is an unexpected failure
	switch ret {
	case nvml.ERROR_NOT_SUPPORTED, nvml.ERROR_FUNCTION_NOT_FOUND:
		return false, true
	case nvml.ERROR_NOT_FOUND:
		return true, true
	default:
		return false, b.extrasFailure(family, msg, ret)
	}
}

func (b *Backend) readVGPUInstance(
	gpuUUID string,
	inst nvml.VgpuInstance,
	avail *availability,
	utilization map[uint32]*collect.VGPUUtilization,
) (collect.VGPUInstance, bool, bool) {
	out := collect.VGPUInstance{ParentUUID: gpuUUID}

	vgpuUUID, readOK := b.readVGPUUUID(inst, avail)
	if !readOK || vgpuUUID == "" {
		return out, false, readOK
	}

	out.UUID = vgpuUUID

	if id, ok := b.vgpu.getInstID(inst); ok {
		out.Utilization = utilization[id]
	}

	for _, step := range []func(nvml.VgpuInstance, *availability, *collect.VGPUInstance) (bool, bool){
		b.readVGPUVMID,
		b.readVGPUType,
		b.readVGPUFbUsage,
		b.readVGPULicense,
	} {
		if gone, ok := step(inst, avail, &out); !ok || gone {
			return out, false, ok
		}
	}

	return out, true, true
}

func (b *Backend) readVGPUUUID(inst nvml.VgpuInstance, avail *availability) (string, bool) {
	if !avail.has(symVGPUInstanceUUID) {
		return "", true
	}

	vgpuUUID, ret := inst.GetUUID()
	if ret != nvml.SUCCESS {
		if ret == nvml.ERROR_NOT_SUPPORTED || ret == nvml.ERROR_FUNCTION_NOT_FOUND || ret == nvml.ERROR_NOT_FOUND {
			return "", true
		}

		return "", b.extrasFailure(vgpuInstanceFamily, "cannot read a vGPU uuid", ret)
	}

	return normalizeVGPUUUID(vgpuUUID), true
}

func (b *Backend) readVGPUVMID(
	inst nvml.VgpuInstance,
	avail *availability,
	out *collect.VGPUInstance,
) (bool, bool) {
	if !avail.has(symVGPUInstanceVMID) {
		return false, true
	}

	vmID, idType, ret := inst.GetVmID()
	if ret != nvml.SUCCESS {
		return b.handleVGPUOptionalError(vgpuInstanceFamily, "cannot read a vGPU VM ID", ret)
	}

	trimmed := strings.TrimSpace(vmID)
	if idType == nvml.VGPU_VM_ID_UUID {
		out.VMID = strings.ToLower(trimmed)
	} else if trimmed != "" {
		out.VMID = trimmed
	}

	return false, true
}

func (b *Backend) readVGPUType(
	inst nvml.VgpuInstance,
	avail *availability,
	out *collect.VGPUInstance,
) (bool, bool) {
	if !avail.has(symVGPUInstanceType) {
		return false, true
	}

	vgpuType, ret := inst.GetType()
	if ret != nvml.SUCCESS {
		return b.handleVGPUOptionalError(vgpuInstanceFamily, "cannot read a vGPU type", ret)
	}

	if gone, ok := b.readVGPUTypeName(vgpuType, avail, out); !ok || gone {
		return gone, ok
	}

	return b.readVGPUTypeFbSize(vgpuType, avail, out)
}

func (b *Backend) readVGPUTypeName(
	vgpuType nvml.VgpuTypeId,
	avail *availability,
	out *collect.VGPUInstance,
) (bool, bool) {
	if !avail.has(symVGPUTypeName) {
		return false, true
	}

	name, ret := vgpuType.GetName()
	if ret == nvml.SUCCESS {
		out.Type = strings.TrimSpace(name)

		return false, true
	}

	return b.handleVGPUOptionalError(vgpuTypesFamily, "cannot read a vGPU type name", ret)
}

func (b *Backend) readVGPUTypeFbSize(
	vgpuType nvml.VgpuTypeId,
	avail *availability,
	out *collect.VGPUInstance,
) (bool, bool) {
	if !avail.has(symVGPUTypeFbSize) {
		return false, true
	}

	size, ret := vgpuType.GetFramebufferSize()
	if ret == nvml.SUCCESS {
		out.MemoryTotal = &size

		return false, true
	}

	return b.handleVGPUOptionalError(vgpuTypesFamily, "cannot read a vGPU type framebuffer size", ret)
}

func (b *Backend) readVGPUFbUsage(
	inst nvml.VgpuInstance,
	avail *availability,
	out *collect.VGPUInstance,
) (bool, bool) {
	if !avail.has(symVGPUInstanceFb) {
		return false, true
	}

	used, ret := inst.GetFbUsage()
	if ret == nvml.SUCCESS {
		out.MemoryUsed = &used

		return false, true
	}

	return b.handleVGPUOptionalError(vgpuInstanceFamily, "cannot read a vGPU framebuffer usage", ret)
}

// readVGPULicense reads whether the vGPU guest holds a license.
//
// nvml.h documents ERROR_DRIVER_NOT_LOADED when the guest has no NVIDIA driver.
// Treat that as an absent license state so it never triggers host NVML
// re-initialization on every cycle.
func (b *Backend) readVGPULicense(
	inst nvml.VgpuInstance,
	avail *availability,
	out *collect.VGPUInstance,
) (bool, bool) {
	if avail.has(symVGPUInstanceLicV2) || avail.has(symVGPUInstanceLic) {
		info, ret := inst.GetLicenseInfo()
		if ret == nvml.ERROR_DRIVER_NOT_LOADED {
			return false, true
		}

		if ret == nvml.SUCCESS {
			licensed := info.IsLicensed != 0
			out.Licensed = &licensed

			return false, true
		}

		return b.handleVGPUOptionalError(vgpuInstanceFamily, "cannot read a vGPU license state", ret)
	}

	if avail.has(symVGPUInstanceLicSt) {
		status, ret := inst.GetLicenseStatus()
		if ret == nvml.ERROR_DRIVER_NOT_LOADED {
			return false, true
		}

		if ret == nvml.SUCCESS {
			licensed := status != 0
			out.Licensed = &licensed

			return false, true
		}

		return b.handleVGPUOptionalError(vgpuInstanceFamily, "cannot read a vGPU license status", ret)
	}

	return false, true
}

func (b *Backend) collectVGPUUtilization(
	dev device,
	avail *availability,
) (map[uint32]*collect.VGPUUtilization, bool) {
	lastSeen := uint64(max(0, b.now().Add(-vgpuUtilLookback).UnixMicro()))

	if avail.has(symVGPUUtilInfo) {
		valueType, samples, ret := b.vgpu.getUtilInfo(dev, lastSeen)
		if ret == nvml.SUCCESS {
			return b.buildVGPUUtilization6(valueType, samples), true
		}

		if ret == nvml.ERROR_NOT_FOUND {
			return nil, true
		}

		if isLifecycleError(ret) {
			return nil, b.extrasFailure(vgpuUtilizationFamily, "cannot read the vGPU utilization", ret)
		}
	}

	if !avail.has(symVGPUUtilization) {
		return nil, true
	}

	valueType, samples, ret := dev.raw().GetVgpuUtilization(lastSeen)
	if ret != nvml.SUCCESS {
		return nil, b.vgpuFailure(vgpuUtilizationFamily, "cannot read the vGPU utilization", ret)
	}

	if valueType < 0 {
		return nil, true
	}

	return b.buildVGPUUtilization4(uint32(valueType), samples), true
}

func (b *Backend) buildVGPUUtilization6(
	valueType uint32,
	samples []nvml.VgpuInstanceUtilization,
) map[uint32]*collect.VGPUUtilization {
	if _, ok := decodeValue(valueType, make([]byte, vgpuValueSize)); !ok {
		b.warnVGPUValueType(valueType)

		return nil
	}

	out := make(map[uint32]*collect.VGPUUtilization, len(samples))

	for _, sample := range samples {
		out[sample.VgpuInstance] = &collect.VGPUUtilization{
			GPURatio:     decodeVGPURatio(valueType, sample.SmUtil[:]),
			MemoryRatio:  decodeVGPURatio(valueType, sample.MemUtil[:]),
			EncoderRatio: decodeVGPURatio(valueType, sample.EncUtil[:]),
			DecoderRatio: decodeVGPURatio(valueType, sample.DecUtil[:]),
			JPEGRatio:    decodeVGPURatio(valueType, sample.JpgUtil[:]),
			OFARatio:     decodeVGPURatio(valueType, sample.OfaUtil[:]),
		}
	}

	return out
}

func (b *Backend) buildVGPUUtilization4(
	valueType uint32,
	samples []nvml.VgpuInstanceUtilizationSample,
) map[uint32]*collect.VGPUUtilization {
	if _, ok := decodeValue(valueType, make([]byte, vgpuValueSize)); !ok {
		b.warnVGPUValueType(valueType)

		return nil
	}

	out := make(map[uint32]*collect.VGPUUtilization, len(samples))

	for _, sample := range samples {
		out[sample.VgpuInstance] = &collect.VGPUUtilization{
			GPURatio:     decodeVGPURatio(valueType, sample.SmUtil[:]),
			MemoryRatio:  decodeVGPURatio(valueType, sample.MemUtil[:]),
			EncoderRatio: decodeVGPURatio(valueType, sample.EncUtil[:]),
			DecoderRatio: decodeVGPURatio(valueType, sample.DecUtil[:]),
		}
	}

	return out
}

func (b *Backend) warnVGPUValueType(valueType uint32) {
	if b.extrasWarned[vgpuUtilizationFamily] {
		return
	}

	if b.extrasWarned == nil {
		b.extrasWarned = map[string]bool{}
	}

	b.extrasWarned[vgpuUtilizationFamily] = true

	b.logger.Warn("cannot decode the vGPU utilization values",
		"family", vgpuUtilizationFamily, "value_type", valueType)
}

func decodeVGPURatio(valueType uint32, raw []byte) *float64 {
	value, ok := decodeValue(valueType, raw)
	if !ok || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > vgpuPercent {
		return nil
	}

	return new(value / vgpuPercent)
}

func normalizeVGPUUUID(uuid string) string {
	return strings.ToLower(strings.TrimSpace(uuid))
}
