//go:build (linux && cgo) || windows

package nvmlnative

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvmlnative/nvml"
)

// virtualizationModeHostVGPU is NVML_GPU_VIRTUALIZATION_MODE_HOST_VGPU: the
// GPU belongs to a hypervisor host that slices it into vGPUs. It is the only
// mode in which the host vGPU entry points have anything to report.
const virtualizationModeHostVGPU = 3

// The driver exports behind the host vGPU seam. Each one is probed at
// initialization and checked before its call, because a missing export does
// not answer with an error: the lazily bound call crashes the process.
const (
	symVGPUActive       = "nvmlDeviceGetActiveVgpus"
	symVGPUUtilization  = "nvmlDeviceGetVgpuUtilization"
	symVGPUUtilInfo     = "nvmlDeviceGetVgpuInstancesUtilizationInfo"
	symVGPUInstanceVMID = "nvmlVgpuInstanceGetVmID"
	symVGPUInstanceUUID = "nvmlVgpuInstanceGetUUID"
	symVGPUInstanceMdev = "nvmlVgpuInstanceGetMdevUUID"
	symVGPUInstanceType = "nvmlVgpuInstanceGetType"
	symVGPUInstanceFb   = "nvmlVgpuInstanceGetFbUsage"
	symVGPUInstanceLic  = "nvmlVgpuInstanceGetLicenseInfo_v2"
	symVGPUTypeName     = "nvmlVgpuTypeGetName"
	symVGPUTypeFbSize   = "nvmlVgpuTypeGetFramebufferSize"
	symVGPUTypeMax      = "nvmlVgpuTypeGetMaxInstances"
)

// The warn-once families of the host vGPU collector, split so that a failing
// utilization or type read stays visible next to a failing inventory read.
const (
	vgpuFamily            = "vgpu"
	vgpuInstanceFamily    = "vgpu-instance"
	vgpuUtilizationFamily = "vgpu-utilization"
	vgpuTypesFamily       = "vgpu-types"
	vgpuVMIDFamily        = "vgpu-vm-id"
)

// vgpuUtilLookback is the stateless lookback window passed to the vGPU
// utilization entry points, which report each vGPU's utilization over the
// driver samples newer than the given timestamp. It mirrors
// processUtilLookback: wide enough to span several driver sampling periods
// (samples are under a second apart on an SR-IOV host), narrow enough that
// the value is a current reading rather than a long average.
const vgpuUtilLookback = 3 * time.Second

// percent converts the driver's 0 to 100 utilization values to ratios.
const percent = 100.0

// vgpuTypeKey identifies a vGPU type on one physical GPU: the maximum
// instance count is a property of the pair, not of the type alone.
type vgpuTypeKey struct {
	gpu string
	id  uint32
}

// vgpuTypeInfo is what the driver reports about one vGPU type on one GPU.
// All of it is fixed for the lifetime of the NVML generation. A nil value is
// one the driver does not serve.
type vgpuTypeInfo struct {
	name string
	// nameUnread: the name read failed in a way a later cycle may recover
	// from, as opposed to a name the driver does not serve at all
	nameUnread   bool
	fbSize       *uint64
	maxInstances *uint64
}

// vgpuRead is the outcome of one driver read about a vGPU instance or type.
type vgpuRead int

const (
	// vgpuReadValue: the value was read.
	vgpuReadValue vgpuRead = iota
	// vgpuReadAbsent: the driver does not serve this value at all (the call
	// is unsupported or its export is missing). The answer will not change
	// within the NVML generation, so the value simply stays unset.
	vgpuReadAbsent
	// vgpuReadGone: the vGPU no longer exists. It was destroyed between the
	// listing and this read.
	vgpuReadGone
	// vgpuReadFailed: an unexpected, possibly transient failure, already
	// logged. A later cycle may succeed.
	vgpuReadFailed
	// vgpuReadAbort: a lifecycle-class failure. Extras collection must stop.
	vgpuReadAbort
)

// collectVGPU appends one hypervisor host GPU's vGPU capacity and the vGPU
// instances active on it. A GPU that is not in host vGPU mode contributes
// nothing and costs no driver call beyond the mode already read for the
// virtualization mode gauge. Reports whether extras collection may continue.
func (b *Backend) collectVGPU(dev device, uuid string, extras *collect.Extras) bool {
	host, ok := b.vgpuHost(dev, uuid, extras)
	if !ok || !host {
		return ok
	}

	avail := b.avail.Load()
	if !avail.has(symVGPUActive) {
		return true
	}

	ids, ret := b.api.deviceGetActiveVgpus(dev.raw())
	if ret != nvml.SUCCESS {
		return b.vgpuFailure(vgpuFamily, "cannot list the active vGPUs", ret)
	}

	extras.VGPUCapacity = append(extras.VGPUCapacity, collect.VGPUCapacity{
		UUID:      uuid,
		Instances: uint64(len(ids)),
	})

	if len(ids) == 0 {
		return true
	}

	return b.collectVGPUInstances(dev, uuid, ids, avail, extras)
}

// collectVGPUInstances appends the listed vGPU instances, each with its most
// recent utilization sample when the driver holds one. Reports whether extras
// collection may continue.
func (b *Backend) collectVGPUInstances(
	dev device,
	uuid string,
	ids []uint32,
	avail *availability,
	extras *collect.Extras,
) bool {
	utilization, ok := b.collectVGPUUtilization(dev, avail)
	if !ok {
		return false
	}

	for _, id := range ids {
		instance, found, readOK := b.readVGPUInstance(dev, uuid, id, avail)
		if !readOK {
			return false
		}

		if !found {
			continue
		}

		instance.Utilization = utilization[id]
		extras.VGPUInstances = append(extras.VGPUInstances, instance)
	}

	return true
}

// vgpuHost tells whether the GPU is in host vGPU mode. The mode was normally
// just read for the virtualization mode gauge, in which case that reading is
// reused; otherwise the driver is asked. The second result reports whether
// extras collection may continue.
func (b *Backend) vgpuHost(dev device, uuid string, extras *collect.Extras) (bool, bool) {
	if last := len(extras.VirtualizationModes) - 1; last >= 0 && extras.VirtualizationModes[last].UUID == uuid {
		return extras.VirtualizationModes[last].Mode == virtualizationModeHostVGPU, true
	}

	mode, ret := dev.GetVirtualizationMode()
	if ret == nvml.SUCCESS {
		return mode == virtualizationModeHostVGPU, true
	}

	if isLifecycleError(ret) {
		return false, b.extrasFailure(vgpuFamily, "cannot read the GPU virtualization mode", ret)
	}

	return false, true
}

// vgpuFailure folds a failed host vGPU call. A return that only means "there
// is nothing here" (the driver does not support the call, or holds no entry)
// is absorbed silently; anything else goes through extrasFailure. Reports
// whether extras collection may continue.
func (b *Backend) vgpuFailure(family, msg string, ret nvml.Return) bool {
	//nolint:exhaustive // every other return is an unexpected failure
	switch ret {
	case nvml.ERROR_NOT_SUPPORTED, nvml.ERROR_FUNCTION_NOT_FOUND, nvml.ERROR_NOT_FOUND:
		return true
	default:
		return b.extrasFailure(family, msg, ret)
	}
}

// classifyVGPURead folds the return of one read about a vGPU instance or
// type into its outcome, logging an unexpected failure once per family.
func (b *Backend) classifyVGPURead(family, msg string, ret nvml.Return) vgpuRead {
	//nolint:exhaustive // every other return is an unexpected failure
	switch ret {
	case nvml.SUCCESS:
		return vgpuReadValue
	case nvml.ERROR_NOT_SUPPORTED, nvml.ERROR_FUNCTION_NOT_FOUND:
		return vgpuReadAbsent
	case nvml.ERROR_NOT_FOUND:
		return vgpuReadGone
	default:
		if !b.extrasFailure(family, msg, ret) {
			return vgpuReadAbort
		}

		return vgpuReadFailed
	}
}

// identityRead tightens a read outcome for a value that is rendered as a
// label. A failed read must not publish the vGPU under an empty label for one
// cycle and its real one the next, which would split every one of its series
// in two, so the instance is skipped for the cycle like one that went away.
func identityRead(read vgpuRead) vgpuRead {
	if read == vgpuReadFailed {
		return vgpuReadGone
	}

	return read
}

// readVGPUInstance reads one active vGPU's identity and memory. The second
// result is false when the vGPU is to be left out of this cycle: it has no
// readable uuid of its own, so its series could not be told apart from
// another vGPU's, it went away between the listing and a read, or one of its
// label values could not be read. The third reports whether extras collection
// may continue.
func (b *Backend) readVGPUInstance(
	dev device,
	gpuUUID string,
	id uint32,
	avail *availability,
) (collect.VGPUInstance, bool, bool) {
	instance := collect.VGPUInstance{
		ParentUUID: gpuUUID,
		ID:         strconv.FormatUint(uint64(id), 10),
	}

	if !avail.has(symVGPUInstanceUUID) {
		return instance, false, true
	}

	uuid, ret := b.api.vgpuInstanceGetUUID(id)
	if read := b.classifyVGPURead(vgpuInstanceFamily, "cannot read a vGPU uuid", ret); read != vgpuReadValue {
		return instance, false, read != vgpuReadAbort
	}

	instance.UUID = normalizeVGPUUUID(uuid)
	if instance.UUID == "" {
		return instance, false, true
	}

	for _, step := range []func(device, uint32, *availability, *collect.VGPUInstance) vgpuRead{
		b.readVGPUInstanceVM,
		b.readVGPUInstanceMdev,
		b.readVGPUInstanceType,
		b.readVGPUInstanceFbUsage,
		b.readVGPUInstanceLicense,
	} {
		//nolint:exhaustive // every other outcome keeps the instance
		switch step(dev, id, avail, &instance) {
		case vgpuReadAbort:
			return instance, false, false
		case vgpuReadGone:
			return instance, false, true
		}
	}

	return instance, true, true
}

// readVGPUInstanceVM fills the uuid of the VM the vGPU is attached to.
func (b *Backend) readVGPUInstanceVM(
	_ device,
	id uint32,
	avail *availability,
	instance *collect.VGPUInstance,
) vgpuRead {
	if !avail.has(symVGPUInstanceVMID) {
		return vgpuReadAbsent
	}

	vmID, idType, ret := b.api.vgpuInstanceGetVMID(id)

	read := identityRead(b.classifyVGPURead(vgpuInstanceFamily, "cannot read a vGPU VM ID", ret))
	if read != vgpuReadValue {
		return read
	}

	switch {
	case idType == nvml.VgpuVMIDTypeUUID:
		instance.VMUUID = normalizeVGPUUUID(vmID)
	case strings.TrimSpace(vmID) != "":
		// a hypervisor that names its VMs by domain id: publishing that
		// under a uuid label would be a wrong value
		b.noteOnce(vgpuVMIDFamily, "the driver identifies vGPU VMs by something other than a uuid, "+
			"leaving the vm_uuid label empty", "vm_id_type", idType)
	}

	return vgpuReadValue
}

// readVGPUInstanceMdev fills the vGPU's mediated device uuid.
func (b *Backend) readVGPUInstanceMdev(
	_ device,
	id uint32,
	avail *availability,
	instance *collect.VGPUInstance,
) vgpuRead {
	if !avail.has(symVGPUInstanceMdev) {
		return vgpuReadAbsent
	}

	mdev, ret := b.api.vgpuInstanceGetMdevUUID(id)

	read := identityRead(b.classifyVGPURead(vgpuInstanceFamily, "cannot read a vGPU mediated device uuid", ret))
	if read == vgpuReadValue {
		instance.MdevUUID = normalizeVGPUUUID(mdev)
	}

	return read
}

// readVGPUInstanceType fills the vGPU's type name and, from the type, its
// framebuffer size and how many vGPUs of that type the GPU can host.
func (b *Backend) readVGPUInstanceType(
	dev device,
	id uint32,
	avail *availability,
	instance *collect.VGPUInstance,
) vgpuRead {
	if !avail.has(symVGPUInstanceType) {
		return vgpuReadAbsent
	}

	typeID, ret := b.api.vgpuInstanceGetType(id)

	read := identityRead(b.classifyVGPURead(vgpuInstanceFamily, "cannot read a vGPU type", ret))
	if read != vgpuReadValue {
		return read
	}

	info, ok := b.vgpuType(dev, instance.ParentUUID, typeID, avail)
	if !ok {
		return vgpuReadAbort
	}

	// the type name is a label like the others: an empty one now and the
	// real one next cycle would split the vGPU's series
	if info.nameUnread {
		return vgpuReadGone
	}

	instance.Type = info.name
	instance.MemoryTotal = info.fbSize
	instance.TypeMaxInstances = info.maxInstances

	return vgpuReadValue
}

// readVGPUInstanceFbUsage fills the framebuffer the guest uses. It is a value,
// not a label: a failed read leaves it absent and keeps the instance. Only
// ERROR_NOT_FOUND, which nvml.h documents for a vGPU that is no longer
// active, skips the instance.
func (b *Backend) readVGPUInstanceFbUsage(
	_ device,
	id uint32,
	avail *availability,
	instance *collect.VGPUInstance,
) vgpuRead {
	if !avail.has(symVGPUInstanceFb) {
		return vgpuReadAbsent
	}

	used, ret := b.api.vgpuInstanceGetFbUsage(id)

	read := b.classifyVGPURead(vgpuInstanceFamily, "cannot read a vGPU framebuffer usage", ret)
	if read == vgpuReadValue {
		instance.MemoryUsed = &used
	}

	return read
}

// readVGPUInstanceLicense fills whether the vGPU's guest holds a license. Like
// the framebuffer usage it is a value, so a failed read leaves it absent and
// keeps the instance, and only ERROR_NOT_FOUND skips it.
//
// The driver answers ERROR_DRIVER_NOT_LOADED when the guest runs no NVIDIA
// driver. That return describes the guest, and must never reach the generic
// failure path: there the same code means this host's driver is gone, and
// would tear NVML down and re-initialize it on every cycle for as long as
// one such guest exists. A guest without a driver has no license state to
// report, so the value stays absent.
func (b *Backend) readVGPUInstanceLicense(
	_ device,
	id uint32,
	avail *availability,
	instance *collect.VGPUInstance,
) vgpuRead {
	if !avail.has(symVGPUInstanceLic) {
		return vgpuReadAbsent
	}

	info, ret := b.api.vgpuInstanceGetLicenseInfo(id)
	if ret == nvml.ERROR_DRIVER_NOT_LOADED {
		return vgpuReadAbsent
	}

	read := b.classifyVGPURead(vgpuInstanceFamily, "cannot read a vGPU license state", ret)
	if read == vgpuReadValue {
		instance.Licensed = &info.IsLicensed
	}

	return read
}

// vgpuType returns what the driver reports about a vGPU type on a GPU, from
// the per-generation cache when a previous read settled every property. The
// second result reports whether extras collection may continue.
func (b *Backend) vgpuType(dev device, gpuUUID string, id uint32, avail *availability) (vgpuTypeInfo, bool) {
	key := vgpuTypeKey{gpu: gpuUUID, id: id}
	if cached, ok := b.vgpuTypes[key]; ok {
		return cached, true
	}

	info, settled, ok := b.readVGPUType(dev, id, avail)
	if !ok {
		return info, false
	}

	// a nameless type is never rendered, so it is not worth a cache entry
	if settled && info.name != "" {
		if b.vgpuTypes == nil {
			b.vgpuTypes = map[vgpuTypeKey]vgpuTypeInfo{}
		}

		b.vgpuTypes[key] = info
	}

	return info, true
}

// readVGPUType asks the driver for a vGPU type's name, framebuffer size and
// instance limit on the GPU. The second result tells whether every property
// is settled: either read, or one the driver does not serve at all. It is
// false after a failure a later cycle could recover from, so that a gap is
// not frozen into the cache. The third reports whether extras collection may
// continue.
func (b *Backend) readVGPUType(dev device, id uint32, avail *availability) (vgpuTypeInfo, bool, bool) {
	var info vgpuTypeInfo

	settled := true

	// one read at a time, so that nothing more is asked of the driver after
	// a lifecycle failure
	for _, step := range []func() vgpuRead{
		func() vgpuRead { return b.readVGPUTypeName(id, avail, &info) },
		func() vgpuRead { return b.readVGPUTypeFbSize(id, avail, &info) },
		func() vgpuRead { return b.readVGPUTypeMaxInstances(dev, id, avail, &info) },
	} {
		//nolint:exhaustive // a read or definitively absent property is settled
		switch step() {
		case vgpuReadAbort:
			return info, false, false
		case vgpuReadGone, vgpuReadFailed:
			settled = false
		}
	}

	return info, settled, true
}

// readVGPUTypeName fills a vGPU type's name.
func (b *Backend) readVGPUTypeName(id uint32, avail *availability, info *vgpuTypeInfo) vgpuRead {
	if !avail.has(symVGPUTypeName) {
		return vgpuReadAbsent
	}

	name, ret := b.api.vgpuTypeGetName(id)

	read := b.classifyVGPURead(vgpuTypesFamily, "cannot read a vGPU type name", ret)
	if read == vgpuReadValue {
		info.name = strings.TrimSpace(name)
	}

	info.nameUnread = read == vgpuReadGone || read == vgpuReadFailed

	return read
}

// readVGPUTypeFbSize fills a vGPU type's framebuffer size.
func (b *Backend) readVGPUTypeFbSize(id uint32, avail *availability, info *vgpuTypeInfo) vgpuRead {
	if !avail.has(symVGPUTypeFbSize) {
		return vgpuReadAbsent
	}

	size, ret := b.api.vgpuTypeGetFramebufferSize(id)

	read := b.classifyVGPURead(vgpuTypesFamily, "cannot read a vGPU type framebuffer size", ret)
	if read == vgpuReadValue {
		info.fbSize = &size
	}

	return read
}

// readVGPUTypeMaxInstances fills how many vGPUs of a type the GPU can host.
func (b *Backend) readVGPUTypeMaxInstances(
	dev device,
	id uint32,
	avail *availability,
	info *vgpuTypeInfo,
) vgpuRead {
	if !avail.has(symVGPUTypeMax) {
		return vgpuReadAbsent
	}

	count, ret := b.api.vgpuTypeGetMaxInstances(dev.raw(), id)

	read := b.classifyVGPURead(vgpuTypesFamily, "cannot read a vGPU type instance limit", ret)
	if read == vgpuReadValue {
		info.maxInstances = new(uint64(count))
	}

	return read
}

// collectVGPUUtilization reads the utilization of every vGPU on the GPU over
// the lookback window and indexes it by vGPU instance id. On R550+ drivers it
// prefers nvmlDeviceGetVgpuInstancesUtilizationInfo so JPEG and OFA engine
// utilization are included. Older drivers, and any driver whose newer entry
// point fails, fall back to nvmlDeviceGetVgpuUtilization with JPEG and OFA
// left nil. A vGPU the driver returns no entry for is absent from the
// result; an idle vGPU is not, the driver reports it as zero. The second
// result reports whether extras collection may continue.
func (b *Backend) collectVGPUUtilization(dev device, avail *availability) (map[uint32]*collect.VGPUUtilization, bool) {
	lastSeen := uint64(max(0, b.now().Add(-vgpuUtilLookback).UnixMicro()))

	if avail.has(symVGPUUtilInfo) {
		valueType, samples, ret := b.api.deviceGetVgpuInstancesUtilizationInfo(dev.raw(), lastSeen)
		if ret == nvml.SUCCESS {
			return b.buildVGPUUtilization(valueType, samples, true), true
		}

		// "no sample in the window" is an answer, and a lifecycle-class
		// return ends the pass. Anything else (the call unsupported on this
		// GPU, a struct version this driver rejects, an unexpected failure)
		// falls through to the original entry point, which reports its own
		// failure if it has one.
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

	valueType, samples, ret := b.api.deviceGetVgpuUtilization(dev.raw(), lastSeen)
	if ret != nvml.SUCCESS {
		return nil, b.vgpuFailure(vgpuUtilizationFamily, "cannot read the vGPU utilization", ret)
	}

	return b.buildVGPUUtilization(valueType, samples, false), true
}

// buildVGPUUtilization decodes the samples and keeps the newest one per vGPU
// instance, the first one when the timestamps tie. The driver does not stamp
// every entry (an idle vGPU's carries the lookback timestamp back, and the
// older entry point leaves it zero), so a timestamp only orders entries here
// and never judges freshness. A value type this build cannot
// decode (a newer driver's) yields no utilization at all rather than a guess,
// and a decoded value that cannot be a percentage is left out on its own.
func (b *Backend) buildVGPUUtilization(
	valueType uint32,
	samples []nvml.VgpuInstanceUtilization,
	withJPEGAndOFA bool,
) map[uint32]*collect.VGPUUtilization {
	if _, ok := decodeValue(valueType, make([]byte, valueSize)); !ok {
		b.noteOnce(vgpuUtilizationFamily, "cannot decode the vGPU utilization values", "value_type", valueType)

		return nil
	}

	ratio := func(raw [valueSize]byte) *float64 {
		value, _ := decodeValue(valueType, raw[:])

		// a percentage is finite and not negative: anything else is not a
		// reading, and is left absent rather than exported
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return nil
		}

		return new(value / percent)
	}

	newest := make(map[uint32]uint64, len(samples))
	out := make(map[uint32]*collect.VGPUUtilization, len(samples))

	for _, sample := range samples {
		if seen, ok := newest[sample.VgpuInstance]; ok && seen >= sample.TimeStamp {
			continue
		}

		newest[sample.VgpuInstance] = sample.TimeStamp

		util := &collect.VGPUUtilization{
			GPURatio:     ratio(sample.SmUtil),
			MemoryRatio:  ratio(sample.MemUtil),
			EncoderRatio: ratio(sample.EncUtil),
			DecoderRatio: ratio(sample.DecUtil),
		}

		if withJPEGAndOFA {
			util.JPEGRatio = ratio(sample.JpgUtil)
			util.OFARatio = ratio(sample.OfaUtil)
		}

		out[sample.VgpuInstance] = util
	}

	return out
}

// noteOnce logs a warning the first time a condition is met that is not a
// failed driver call, sharing the once-per-family bookkeeping of warnOnce.
func (b *Backend) noteOnce(family, msg string, args ...any) {
	if b.extrasWarned[family] {
		return
	}

	if b.extrasWarned == nil {
		b.extrasWarned = map[string]bool{}
	}

	b.extrasWarned[family] = true

	b.logger.Warn(msg, append([]any{"family", family}, args...)...)
}

// normalizeVGPUUUID renders a uuid the host vGPU entry points return (a vGPU
// instance's, its VM's, its mediated device's) the way every other uuid label
// is rendered: trimmed and lowercase.
func normalizeVGPUUUID(uuid string) string {
	return strings.ToLower(strings.TrimSpace(uuid))
}
