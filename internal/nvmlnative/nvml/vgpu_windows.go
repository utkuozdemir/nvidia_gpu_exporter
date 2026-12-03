//go:build windows

package nvml

// The host vGPU entry points are not bound on Windows: the exporter has no
// Windows vGPU host to verify a hand-written nvml.dll binding against, so
// every call reports the feature as unsupported and the collector emits
// nothing.

// DeviceGetActiveVgpus is not bound on Windows.
func DeviceGetActiveVgpus(Device) ([]uint32, Return) {
	return nil, ERROR_NOT_SUPPORTED
}

// DeviceGetVgpuUtilization is not bound on Windows.
func DeviceGetVgpuUtilization(Device, uint64) (uint32, []VgpuInstanceUtilization, Return) {
	return 0, nil, ERROR_NOT_SUPPORTED
}

// DeviceGetVgpuInstancesUtilizationInfo is not bound on Windows.
func DeviceGetVgpuInstancesUtilizationInfo(Device, uint64) (uint32, []VgpuInstanceUtilization, Return) {
	return 0, nil, ERROR_NOT_SUPPORTED
}

// VgpuInstanceGetVmID is not bound on Windows.
func VgpuInstanceGetVmID(uint32) (string, uint32, Return) {
	return "", 0, ERROR_NOT_SUPPORTED
}

// VgpuInstanceGetUUID is not bound on Windows.
func VgpuInstanceGetUUID(uint32) (string, Return) {
	return "", ERROR_NOT_SUPPORTED
}

// VgpuInstanceGetMdevUUID is not bound on Windows.
func VgpuInstanceGetMdevUUID(uint32) (string, Return) {
	return "", ERROR_NOT_SUPPORTED
}

// VgpuInstanceGetType is not bound on Windows.
func VgpuInstanceGetType(uint32) (uint32, Return) {
	return 0, ERROR_NOT_SUPPORTED
}

// VgpuInstanceGetFbUsage is not bound on Windows.
func VgpuInstanceGetFbUsage(uint32) (uint64, Return) {
	return 0, ERROR_NOT_SUPPORTED
}

// VgpuInstanceGetLicenseInfo is not bound on Windows.
func VgpuInstanceGetLicenseInfo(uint32) (VgpuLicenseInfo, Return) {
	return VgpuLicenseInfo{}, ERROR_NOT_SUPPORTED
}

// VgpuTypeGetName is not bound on Windows.
func VgpuTypeGetName(uint32) (string, Return) {
	return "", ERROR_NOT_SUPPORTED
}

// VgpuTypeGetFramebufferSize is not bound on Windows.
func VgpuTypeGetFramebufferSize(uint32) (uint64, Return) {
	return 0, ERROR_NOT_SUPPORTED
}

// VgpuTypeGetMaxInstances is not bound on Windows.
func VgpuTypeGetMaxInstances(Device, uint32) (uint32, Return) {
	return 0, ERROR_NOT_SUPPORTED
}
