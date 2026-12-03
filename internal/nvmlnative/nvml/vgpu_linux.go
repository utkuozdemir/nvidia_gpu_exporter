//go:build linux && cgo

package nvml

/*
#include <stdint.h>
#include <stdlib.h>

// nvmlVgpuInstance_t and nvmlVgpuTypeId_t are both `unsigned int`, the enum
// out-parameters are int-sized, and the 64-bit out-parameters are C's widest
// unsigned integer, which is uint64_t on every LP64 target this file builds
// for. The prototypes below therefore use fixed-width types throughout.
extern int nvmlDeviceGetActiveVgpus(void *device, uint32_t *vgpuCount, uint32_t *vgpuInstances);
extern int nvmlVgpuInstanceGetVmID(uint32_t vgpuInstance, char *vmId, uint32_t size, uint32_t *vmIdType);
extern int nvmlVgpuInstanceGetUUID(uint32_t vgpuInstance, char *uuid, uint32_t size);
extern int nvmlVgpuInstanceGetMdevUUID(uint32_t vgpuInstance, char *mdevUuid, uint32_t size);
extern int nvmlVgpuInstanceGetType(uint32_t vgpuInstance, uint32_t *vgpuTypeId);
extern int nvmlVgpuInstanceGetFbUsage(uint32_t vgpuInstance, uint64_t *fbUsage);
extern int nvmlVgpuTypeGetName(uint32_t vgpuTypeId, char *vgpuTypeName, uint32_t *size);
extern int nvmlVgpuTypeGetFramebufferSize(uint32_t vgpuTypeId, uint64_t *fbSize);
extern int nvmlVgpuTypeGetMaxInstances(void *device, uint32_t vgpuTypeId, uint32_t *vgpuInstanceCount);

// nvmlValue_t is a union whose widest members are 8 bytes (a double and a
// 64-bit integer), so a uint64_t mirrors its size and alignment. The bytes are
// handed to Go untouched and decoded there by the returned value type.

// mirrors nvmlVgpuInstanceUtilizationSample_t
typedef struct {
	uint32_t vgpuInstance;
	uint64_t timeStamp;
	uint64_t smUtil;
	uint64_t memUtil;
	uint64_t encUtil;
	uint64_t decUtil;
} exporterNvmlVgpuInstanceUtilizationSample;

// mirrors nvmlVgpuInstanceUtilizationInfo_v1_t
typedef struct {
	uint64_t timeStamp;
	uint32_t vgpuInstance;
	uint64_t smUtil;
	uint64_t memUtil;
	uint64_t encUtil;
	uint64_t decUtil;
	uint64_t jpgUtil;
	uint64_t ofaUtil;
} exporterNvmlVgpuInstanceUtilizationInfoV1;

// mirrors nvmlVgpuInstancesUtilizationInfo_v1_t
typedef struct {
	uint32_t version;
	uint32_t sampleValType;
	uint32_t vgpuInstanceCount;
	uint64_t lastSeenTimeStamp;
	exporterNvmlVgpuInstanceUtilizationInfoV1 *vgpuUtilArray;
} exporterNvmlVgpuInstancesUtilizationInfoV1;

// the driver validates the versioned struct by its size, and reads the sample
// arrays by these strides: pin all three against the LP64 layout of nvml.h
_Static_assert(sizeof(exporterNvmlVgpuInstanceUtilizationSample) == 48, "vGPU utilization sample layout");
_Static_assert(sizeof(exporterNvmlVgpuInstanceUtilizationInfoV1) == 64, "vGPU utilization info layout");
_Static_assert(sizeof(exporterNvmlVgpuInstancesUtilizationInfoV1) == 32, "vGPU utilization request layout");

extern int nvmlDeviceGetVgpuUtilization(
	void *device,
	uint64_t lastSeenTimeStamp,
	uint32_t *sampleValType,
	uint32_t *vgpuInstanceSamplesCount,
	exporterNvmlVgpuInstanceUtilizationSample *utilizationSamples
);

extern int nvmlDeviceGetVgpuInstancesUtilizationInfo(
	void *device,
	exporterNvmlVgpuInstancesUtilizationInfoV1 *vgpuUtilInfo
);

// mirrors nvmlVgpuLicenseExpiry_t
typedef struct {
	uint32_t year;
	uint16_t month;
	uint16_t day;
	uint16_t hour;
	uint16_t min;
	uint16_t sec;
	uint8_t status;
} exporterNvmlVgpuLicenseExpiry;

// mirrors nvmlVgpuLicenseInfo_t
typedef struct {
	uint8_t isLicensed;
	exporterNvmlVgpuLicenseExpiry licenseExpiry;
	uint32_t currentState;
} exporterNvmlVgpuLicenseInfo;

// the driver fills this struct by its own layout: pin ours against nvml.h
_Static_assert(sizeof(exporterNvmlVgpuLicenseExpiry) == 16, "vGPU license expiry layout");
_Static_assert(sizeof(exporterNvmlVgpuLicenseInfo) == 24, "vGPU license info layout");

extern int nvmlVgpuInstanceGetLicenseInfo_v2(uint32_t vgpuInstance, exporterNvmlVgpuLicenseInfo *licenseInfo);

typedef struct {
	int ret;
	uint8_t isLicensed;
	uint32_t currentState;
} exporterVgpuLicenseResult;

static exporterVgpuLicenseResult exporterVgpuInstanceGetLicenseInfo(uint32_t vgpuInstance) {
	exporterNvmlVgpuLicenseInfo info = {0};
	exporterVgpuLicenseResult out = {0, 0, 0};
	out.ret = nvmlVgpuInstanceGetLicenseInfo_v2(vgpuInstance, &info);
	out.isLicensed = info.isLicensed;
	out.currentState = info.currentState;
	return out;
}

typedef struct {
	int ret;
	uint32_t count;
	uint32_t valType;
} exporterVgpuUtilCall;

typedef struct {
	int ret;
	uint32_t value;
} exporterVgpuUint32Result;

typedef struct {
	int ret;
	uint64_t value;
} exporterVgpuUint64Result;

static exporterVgpuUtilCall exporterCallVgpuUtilization(
	uintptr_t device,
	uint64_t lastSeenTimeStamp,
	uintptr_t samples,
	uint32_t countIn
) {
	exporterVgpuUtilCall out = {0, countIn, 0};
	out.ret = nvmlDeviceGetVgpuUtilization(
		(void *)device,
		lastSeenTimeStamp,
		&out.valType,
		&out.count,
		(exporterNvmlVgpuInstanceUtilizationSample *)samples
	);
	return out;
}

static exporterVgpuUtilCall exporterCallVgpuInstancesUtilizationInfo(
	uintptr_t device,
	uint64_t lastSeenTimeStamp,
	uintptr_t samples,
	uint32_t countIn
) {
	exporterNvmlVgpuInstancesUtilizationInfoV1 info = {0, 0, 0, 0, NULL};
	info.version = (uint32_t)(sizeof(exporterNvmlVgpuInstancesUtilizationInfoV1) | (1U << 24U));
	info.vgpuInstanceCount = countIn;
	info.lastSeenTimeStamp = lastSeenTimeStamp;
	info.vgpuUtilArray = (exporterNvmlVgpuInstanceUtilizationInfoV1 *)samples;
	exporterVgpuUtilCall out = {0, 0, 0};
	out.ret = nvmlDeviceGetVgpuInstancesUtilizationInfo((void *)device, &info);
	out.count = info.vgpuInstanceCount;
	out.valType = info.sampleValType;
	return out;
}

static exporterVgpuUint32Result exporterVgpuInstanceGetType(uint32_t vgpuInstance) {
	exporterVgpuUint32Result out = {0, 0};
	out.ret = nvmlVgpuInstanceGetType(vgpuInstance, &out.value);
	return out;
}

static exporterVgpuUint64Result exporterVgpuInstanceGetFbUsage(uint32_t vgpuInstance) {
	exporterVgpuUint64Result out = {0, 0};
	out.ret = nvmlVgpuInstanceGetFbUsage(vgpuInstance, &out.value);
	return out;
}

static exporterVgpuUint64Result exporterVgpuTypeGetFramebufferSize(uint32_t vgpuTypeId) {
	exporterVgpuUint64Result out = {0, 0};
	out.ret = nvmlVgpuTypeGetFramebufferSize(vgpuTypeId, &out.value);
	return out;
}

static exporterVgpuUint32Result exporterVgpuTypeGetMaxInstances(uintptr_t device, uint32_t vgpuTypeId) {
	exporterVgpuUint32Result out = {0, 0};
	out.ret = nvmlVgpuTypeGetMaxInstances((void *)device, vgpuTypeId, &out.value);
	return out;
}

static exporterVgpuUint32Result exporterDeviceGetActiveVgpus(
	uintptr_t device,
	uint32_t *ids,
	uint32_t countIn
) {
	exporterVgpuUint32Result out = {0, countIn};
	out.ret = nvmlDeviceGetActiveVgpus((void *)device, &out.value, ids);
	return out;
}

static exporterVgpuUint32Result exporterVgpuInstanceGetVmID(uint32_t vgpuInstance, char *buf, uint32_t size) {
	exporterVgpuUint32Result out = {0, 0};
	out.ret = nvmlVgpuInstanceGetVmID(vgpuInstance, buf, size, &out.value);
	return out;
}

static int exporterVgpuTypeGetName(uint32_t vgpuTypeId, char *buf, uint32_t size) {
	uint32_t length = size;
	return nvmlVgpuTypeGetName(vgpuTypeId, buf, &length);
}
*/
import "C"

import (
	"bytes"
	"encoding/binary"
	"unsafe"
)

const (
	// vgpuStringBufferSize covers every vGPU string the driver returns: the
	// VM ID and the uuids are bounded by NVML_DEVICE_UUID_BUFFER_SIZE (80)
	// and the type name by NVML_DEVICE_NAME_BUFFER_SIZE (64).
	vgpuStringBufferSize = 96
	// vgpuListInitial is the first id-list buffer, sized so that a real GPU
	// answers in one call: the densest vGPU types place a few dozen
	// instances on one GPU.
	vgpuListInitial = 64
	// vgpuListRetries bounds the grow-and-retry loop, vgpuListHeadroom
	// absorbs instances created between two calls, and vgpuListMax rejects
	// a count no driver can mean.
	vgpuListRetries  = 4
	vgpuListHeadroom = 8
	vgpuListMax      = 1 << 16
)

// DeviceGetActiveVgpus lists the ids of the vGPU instances active on a
// hypervisor host GPU. It drives the driver's id-list protocol: the caller
// passes a buffer and its element count, and an undersized buffer is answered
// with ERROR_INSUFFICIENT_SIZE plus the required count. The first call
// already carries a real buffer, so the common case is a single driver call,
// and the retries are bounded, unlike go-nvml's doubling loop.
func DeviceGetActiveVgpus(device Device) ([]uint32, Return) {
	handle, ok := rawDeviceHandle(device)
	if !ok {
		return nil, ERROR_INVALID_ARGUMENT
	}

	devPtr := C.uintptr_t(uintptr(handle))
	size := vgpuListInitial
	ret := ERROR_INSUFFICIENT_SIZE

	for range vgpuListRetries {
		ids := make([]uint32, size)

		res := C.exporterDeviceGetActiveVgpus(
			devPtr,
			(*C.uint32_t)(unsafe.Pointer(&ids[0])),
			C.uint32_t(size),
		)
		ret = Return(res.ret)

		if ret == SUCCESS {
			return ids[:min(int(res.value), size)], SUCCESS
		}

		if ret != ERROR_INSUFFICIENT_SIZE {
			return nil, ret
		}

		if int(res.value) > vgpuListMax {
			return nil, ERROR_MEMORY
		}

		// grow even if the driver did not report a larger count, so a
		// retry is never a repeat of the call that just failed
		size = max(int(res.value), size) + vgpuListHeadroom
	}

	return nil, ret
}

// VgpuInstanceGetVmID returns the ID of the VM a vGPU instance is attached
// to, and the type of that ID (VgpuVMIDTypeUUID or VgpuVMIDTypeDomainID).
func VgpuInstanceGetVmID(vgpuInstance uint32) (string, uint32, Return) {
	buf := make([]byte, vgpuStringBufferSize)
	res := C.exporterVgpuInstanceGetVmID(
		C.uint32_t(vgpuInstance),
		(*C.char)(unsafe.Pointer(&buf[0])),
		C.uint32_t(vgpuStringBufferSize),
	)

	return cString(buf), uint32(res.value), Return(res.ret)
}

// VgpuInstanceGetUUID returns a vGPU instance's own uuid.
func VgpuInstanceGetUUID(vgpuInstance uint32) (string, Return) {
	buf := make([]byte, vgpuStringBufferSize)
	ret := Return(C.nvmlVgpuInstanceGetUUID(
		C.uint32_t(vgpuInstance),
		(*C.char)(unsafe.Pointer(&buf[0])),
		C.uint32_t(vgpuStringBufferSize),
	))

	return cString(buf), ret
}

// VgpuInstanceGetMdevUUID returns the mediated device uuid of a vGPU
// instance.
func VgpuInstanceGetMdevUUID(vgpuInstance uint32) (string, Return) {
	buf := make([]byte, vgpuStringBufferSize)
	ret := Return(C.nvmlVgpuInstanceGetMdevUUID(
		C.uint32_t(vgpuInstance),
		(*C.char)(unsafe.Pointer(&buf[0])),
		C.uint32_t(vgpuStringBufferSize),
	))

	return cString(buf), ret
}

// VgpuInstanceGetType returns the id of a vGPU instance's vGPU type.
func VgpuInstanceGetType(vgpuInstance uint32) (uint32, Return) {
	res := C.exporterVgpuInstanceGetType(C.uint32_t(vgpuInstance))

	return uint32(res.value), Return(res.ret)
}

// VgpuInstanceGetFbUsage returns the framebuffer a vGPU instance's guest
// currently uses, in bytes.
func VgpuInstanceGetFbUsage(vgpuInstance uint32) (uint64, Return) {
	res := C.exporterVgpuInstanceGetFbUsage(C.uint32_t(vgpuInstance))

	return uint64(res.value), Return(res.ret)
}

// VgpuInstanceGetLicenseInfo returns the licensing state of a vGPU instance's
// guest, through the _v2 entry point (R525+). It answers
// ERROR_DRIVER_NOT_LOADED when the guest runs no NVIDIA driver: that return
// describes the guest, not this host's driver.
func VgpuInstanceGetLicenseInfo(vgpuInstance uint32) (VgpuLicenseInfo, Return) {
	res := C.exporterVgpuInstanceGetLicenseInfo(C.uint32_t(vgpuInstance))

	return VgpuLicenseInfo{
		IsLicensed:   res.isLicensed != 0,
		CurrentState: uint32(res.currentState),
	}, Return(res.ret)
}

// VgpuTypeGetName returns a vGPU type's name (for example "NVIDIA L40S-24Q").
func VgpuTypeGetName(vgpuTypeID uint32) (string, Return) {
	buf := make([]byte, vgpuStringBufferSize)
	ret := Return(C.exporterVgpuTypeGetName(
		C.uint32_t(vgpuTypeID),
		(*C.char)(unsafe.Pointer(&buf[0])),
		C.uint32_t(vgpuStringBufferSize),
	))

	return cString(buf), ret
}

// VgpuTypeGetFramebufferSize returns a vGPU type's framebuffer size, in
// bytes.
func VgpuTypeGetFramebufferSize(vgpuTypeID uint32) (uint64, Return) {
	res := C.exporterVgpuTypeGetFramebufferSize(C.uint32_t(vgpuTypeID))

	return uint64(res.value), Return(res.ret)
}

// VgpuTypeGetMaxInstances returns how many vGPUs of a vGPU type a hypervisor
// host GPU can host at most.
func VgpuTypeGetMaxInstances(device Device, vgpuTypeID uint32) (uint32, Return) {
	handle, ok := rawDeviceHandle(device)
	if !ok {
		return 0, ERROR_INVALID_ARGUMENT
	}

	res := C.exporterVgpuTypeGetMaxInstances(C.uintptr_t(uintptr(handle)), C.uint32_t(vgpuTypeID))

	return uint32(res.value), Return(res.ret)
}

// DeviceGetVgpuUtilization reads the most recent utilization sample of every
// vGPU instance on a hypervisor host GPU through the original entry point,
// which every driver exports. It returns the value type the utilization
// unions are to be decoded with. JpgUtil and OfaUtil stay zero: this entry
// point does not report them.
func DeviceGetVgpuUtilization(
	device Device,
	lastSeenTimestamp uint64,
) (uint32, []VgpuInstanceUtilization, Return) {
	return deviceVgpuUtilization(
		device,
		C.size_t(unsafe.Sizeof(C.exporterNvmlVgpuInstanceUtilizationSample{})),
		func(devPtr, samples C.uintptr_t, count C.uint32_t) C.exporterVgpuUtilCall {
			return C.exporterCallVgpuUtilization(devPtr, C.uint64_t(lastSeenTimestamp), samples, count)
		},
		func(buf unsafe.Pointer, written int) []VgpuInstanceUtilization {
			raw := unsafe.Slice((*C.exporterNvmlVgpuInstanceUtilizationSample)(buf), written)
			out := make([]VgpuInstanceUtilization, len(raw))

			for idx, sample := range raw {
				out[idx] = VgpuInstanceUtilization{
					VgpuInstance: uint32(sample.vgpuInstance),
					TimeStamp:    uint64(sample.timeStamp),
					SmUtil:       valueBytes(sample.smUtil),
					MemUtil:      valueBytes(sample.memUtil),
					EncUtil:      valueBytes(sample.encUtil),
					DecUtil:      valueBytes(sample.decUtil),
				}
			}

			return out
		},
	)
}

// DeviceGetVgpuInstancesUtilizationInfo reads the most recent utilization
// sample of every vGPU instance on a hypervisor host GPU through the newer
// entry point (R550+), which adds the JPEG and OFA engines. go-nvml's Device
// method takes no timestamp and passes no sample array, so the call is driven
// directly here, like DeviceGetProcessesUtilizationInfo.
func DeviceGetVgpuInstancesUtilizationInfo(
	device Device,
	lastSeenTimestamp uint64,
) (uint32, []VgpuInstanceUtilization, Return) {
	return deviceVgpuUtilization(
		device,
		C.size_t(unsafe.Sizeof(C.exporterNvmlVgpuInstanceUtilizationInfoV1{})),
		func(devPtr, samples C.uintptr_t, count C.uint32_t) C.exporterVgpuUtilCall {
			return C.exporterCallVgpuInstancesUtilizationInfo(devPtr, C.uint64_t(lastSeenTimestamp), samples, count)
		},
		func(buf unsafe.Pointer, written int) []VgpuInstanceUtilization {
			raw := unsafe.Slice((*C.exporterNvmlVgpuInstanceUtilizationInfoV1)(buf), written)
			out := make([]VgpuInstanceUtilization, len(raw))

			for idx, sample := range raw {
				out[idx] = VgpuInstanceUtilization{
					VgpuInstance: uint32(sample.vgpuInstance),
					TimeStamp:    uint64(sample.timeStamp),
					SmUtil:       valueBytes(sample.smUtil),
					MemUtil:      valueBytes(sample.memUtil),
					EncUtil:      valueBytes(sample.encUtil),
					DecUtil:      valueBytes(sample.decUtil),
					JpgUtil:      valueBytes(sample.jpgUtil),
					OfaUtil:      valueBytes(sample.ofaUtil),
				}
			}

			return out
		},
	)
}

// deviceVgpuUtilization drives either utilization entry point. Both answer
// one sample per vGPU instance into a caller-allocated array and report an
// undersized one with ERROR_INSUFFICIENT_SIZE plus the required count. The
// first call already carries a real array rather than probing for the count:
// nvml.h documents a zero count as an invalid argument for the newer entry
// point, and a zero count with a non-NULL array as one for the older.
func deviceVgpuUtilization(
	device Device,
	elemSize C.size_t,
	call func(devPtr, samples C.uintptr_t, count C.uint32_t) C.exporterVgpuUtilCall,
	convert func(buf unsafe.Pointer, written int) []VgpuInstanceUtilization,
) (uint32, []VgpuInstanceUtilization, Return) {
	handle, ok := rawDeviceHandle(device)
	if !ok {
		return 0, nil, ERROR_INVALID_ARGUMENT
	}

	devPtr := C.uintptr_t(uintptr(handle))
	size := vgpuListInitial
	ret := ERROR_INSUFFICIENT_SIZE

	for range vgpuListRetries {
		cBuf := C.calloc(C.size_t(size), elemSize)
		if cBuf == nil {
			return 0, nil, ERROR_MEMORY
		}

		res := call(devPtr, C.uintptr_t(uintptr(cBuf)), C.uint32_t(size))
		ret = Return(res.ret)

		if ret == SUCCESS {
			out := convert(cBuf, min(int(res.count), size))
			C.free(cBuf)

			return uint32(res.valType), out, SUCCESS
		}

		C.free(cBuf)

		if ret != ERROR_INSUFFICIENT_SIZE {
			return 0, nil, ret
		}

		if int(res.count) > vgpuListMax {
			return 0, nil, ERROR_MEMORY
		}

		size = max(int(res.count), size) + vgpuListHeadroom
	}

	return 0, nil, ret
}

// valueBytes hands one driver value union to Go as its raw bytes, in the
// little-endian order the collector decodes every NVML value union in.
func valueBytes(value C.uint64_t) [8]byte {
	var out [8]byte

	binary.LittleEndian.PutUint64(out[:], uint64(value))

	return out
}

// cString cuts a NUL-terminated driver string out of its buffer.
func cString(buf []byte) string {
	if end := bytes.IndexByte(buf, 0); end >= 0 {
		buf = buf[:end]
	}

	return string(buf)
}
