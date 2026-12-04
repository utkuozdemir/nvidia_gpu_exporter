//go:build linux && cgo

package nvml

/*
#include <stdint.h>
#include <stdlib.h>

// nvmlValue_t is a union whose widest members are 8 bytes (a double and a
// 64-bit integer), so a uint64_t mirrors its size and alignment. The bytes are
// handed to Go untouched and decoded there by the returned value type.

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
// array by this stride: pin both against the LP64 layout of nvml.h
_Static_assert(sizeof(exporterNvmlVgpuInstanceUtilizationInfoV1) == 64, "vGPU utilization info layout");
_Static_assert(sizeof(exporterNvmlVgpuInstancesUtilizationInfoV1) == 32, "vGPU utilization request layout");

extern int nvmlDeviceGetVgpuInstancesUtilizationInfo(
	void *device,
	exporterNvmlVgpuInstancesUtilizationInfoV1 *vgpuUtilInfo
);

typedef struct {
	int ret;
	uint32_t count;
	uint32_t valType;
} exporterVgpuUtilCall;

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
*/
import "C"

import (
	"encoding/binary"
	"reflect"
	"unsafe"
)

const (
	vgpuUtilInitial  = 64
	vgpuUtilRetries  = 4
	vgpuUtilHeadroom = 8
	vgpuUtilMax      = 1 << 16
)

// VgpuInstanceUtilization is one vGPU instance's utilization sample from
// nvmlDeviceGetVgpuInstancesUtilizationInfo. Each engine field holds the raw
// bytes of the driver's value union, decoded using the returned value type.
type VgpuInstanceUtilization struct {
	VgpuInstance uint32
	SmUtil       [8]byte
	MemUtil      [8]byte
	EncUtil      [8]byte
	DecUtil      [8]byte
	JpgUtil      [8]byte
	OfaUtil      [8]byte
}

// VgpuInstanceID extracts the numeric vGPU instance id from a go-nvml
// VgpuInstance handle (which wraps an unexported uint32 type).
func VgpuInstanceID(inst VgpuInstance) (uint32, bool) {
	val := reflect.ValueOf(inst)
	if !val.IsValid() || !val.CanUint() {
		return 0, false
	}

	return uint32(val.Uint()), true
}

// DeviceGetVgpuInstancesUtilizationInfo reads the most recent utilization
// sample of every vGPU instance on a hypervisor host GPU through the R550+
// entry point (adding JPEG and OFA). go-nvml's Device method takes no timestamp
// and passes no sample array, so the call is driven directly here.
func DeviceGetVgpuInstancesUtilizationInfo(
	device Device,
	lastSeenTimestamp uint64,
) (uint32, []VgpuInstanceUtilization, Return) {
	handle, ok := rawDeviceHandle(device)
	if !ok {
		return 0, nil, ERROR_INVALID_ARGUMENT
	}

	devPtr := C.uintptr_t(uintptr(handle))
	size := vgpuUtilInitial
	ret := ERROR_INSUFFICIENT_SIZE
	elemSize := C.size_t(unsafe.Sizeof(C.exporterNvmlVgpuInstanceUtilizationInfoV1{}))

	for range vgpuUtilRetries {
		cBuf := C.calloc(C.size_t(size), elemSize)
		if cBuf == nil {
			return 0, nil, ERROR_MEMORY
		}

		res := C.exporterCallVgpuInstancesUtilizationInfo(
			devPtr,
			C.uint64_t(lastSeenTimestamp),
			C.uintptr_t(uintptr(cBuf)),
			C.uint32_t(size),
		)
		ret = Return(res.ret)

		if ret == SUCCESS {
			raw := unsafe.Slice((*C.exporterNvmlVgpuInstanceUtilizationInfoV1)(cBuf), min(int(res.count), size))
			out := convertVGPUUtilizationSamples(raw)
			C.free(cBuf)

			return uint32(res.valType), out, SUCCESS
		}

		C.free(cBuf)

		if ret != ERROR_INSUFFICIENT_SIZE {
			return 0, nil, ret
		}

		if int(res.count) > vgpuUtilMax {
			return 0, nil, ERROR_MEMORY
		}

		size = max(int(res.count), size) + vgpuUtilHeadroom
	}

	return 0, nil, ret
}

func convertVGPUUtilizationSamples(
	raw []C.exporterNvmlVgpuInstanceUtilizationInfoV1,
) []VgpuInstanceUtilization {
	out := make([]VgpuInstanceUtilization, len(raw))

	for idx, sample := range raw {
		var sm, mem, enc, dec, jpg, ofa [8]byte

		binary.LittleEndian.PutUint64(sm[:], uint64(sample.smUtil))
		binary.LittleEndian.PutUint64(mem[:], uint64(sample.memUtil))
		binary.LittleEndian.PutUint64(enc[:], uint64(sample.encUtil))
		binary.LittleEndian.PutUint64(dec[:], uint64(sample.decUtil))
		binary.LittleEndian.PutUint64(jpg[:], uint64(sample.jpgUtil))
		binary.LittleEndian.PutUint64(ofa[:], uint64(sample.ofaUtil))

		out[idx] = VgpuInstanceUtilization{
			VgpuInstance: uint32(sample.vgpuInstance),
			SmUtil:       sm,
			MemUtil:      mem,
			EncUtil:      enc,
			DecUtil:      dec,
			JpgUtil:      jpg,
			OfaUtil:      ofa,
		}
	}

	return out
}
