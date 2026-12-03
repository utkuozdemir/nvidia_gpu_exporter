//go:build (linux && cgo) || windows

package nvml

// The host vGPU entry points identify vGPU instances and vGPU types by the
// driver's plain numeric ids (nvmlVgpuInstance_t and nvmlVgpuTypeId_t, both
// unsigned int). The binding keeps them as uint32 on purpose: the utilization
// samples carry the raw instance id, so the collector must be able to join a
// sample to an instance without going through an opaque handle type.

// VM ID types reported next to a vGPU instance's VM ID
// (nvmlVgpuVmIdType_t).
const (
	// VgpuVMIDTypeDomainID marks a VM ID that is a hypervisor domain id.
	VgpuVMIDTypeDomainID uint32 = 0
	// VgpuVMIDTypeUUID marks a VM ID that is the VM's uuid.
	VgpuVMIDTypeUUID uint32 = 1
)

// VgpuLicenseInfo is the licensing state of a vGPU instance's guest, the part
// of nvmlVgpuLicenseInfo_t the exporter reads.
type VgpuLicenseInfo struct {
	// IsLicensed reports whether the guest currently holds a license.
	IsLicensed bool
	// CurrentState is the guest's license state (NVML_GRID_LICENSE_STATE_*).
	CurrentState uint32
}

// VgpuInstanceUtilization is one vGPU instance's utilization sample. Each
// utilization field holds the raw bytes of the driver's value union, to be
// decoded by the value type returned alongside the samples. JpgUtil and
// OfaUtil are only filled by DeviceGetVgpuInstancesUtilizationInfo.
type VgpuInstanceUtilization struct {
	// VgpuInstance is the driver's vGPU instance id.
	VgpuInstance uint32
	// TimeStamp is the CPU timestamp of the sample, in microseconds.
	TimeStamp uint64
	SmUtil    [8]byte
	MemUtil   [8]byte
	EncUtil   [8]byte
	DecUtil   [8]byte
	JpgUtil   [8]byte
	OfaUtil   [8]byte
}
