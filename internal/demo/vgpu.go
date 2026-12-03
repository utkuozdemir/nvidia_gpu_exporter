package demo

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"regexp"
	"strconv"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
)

// virtualizationModeHostVGPU is the virtualization mode a hypervisor host GPU
// in vGPU mode reports (see the nvidia_smi_virtualization_mode metric).
const virtualizationModeHostVGPU = 3

// vgpuGPUConfig simulates one GPU as a hypervisor host in vGPU mode. Like a
// real host with a homogeneous placement, the GPU serves vGPUs of one type.
type vgpuGPUConfig struct {
	GPU int `yaml:"gpu"`
	// Type is the vGPU type name (for example "NVIDIA L40S-24Q").
	Type string `yaml:"type"`
	// MemoryTotalBytes overrides the type's framebuffer size; the default is
	// parsed from the size token ending the type name.
	MemoryTotalBytes uint64 `yaml:"memory-total-bytes"` //nolint:tagliatelle // kebab-case config keys
	// MaxInstances is how many vGPUs of the type the GPU can host; the
	// default is the number of configured instances, at least one.
	MaxInstances int `yaml:"max-instances"` //nolint:tagliatelle // kebab-case config keys
	// Instances are the vGPUs placed on the GPU; none simulates an empty
	// host.
	Instances []vgpuInstanceConfig `yaml:"instances"`
}

// vgpuInstanceConfig is one vGPU placed on a host GPU.
type vgpuInstanceConfig struct {
	// Busy marks a vGPU whose guest runs a workload; the others idle.
	Busy bool `yaml:"busy"`
}

// vgpuTypeSizeRe extracts the framebuffer size token ending a vGPU type name
// ("NVIDIA L40S-24Q" is a 24 GiB type).
var vgpuTypeSizeRe = regexp.MustCompile(`-(\d+)[A-Za-z]$`)

// vgpuTypeMemoryBytes parses the framebuffer size out of a vGPU type name,
// zero when the name carries no size token.
func vgpuTypeMemoryBytes(typeName string) uint64 {
	match := vgpuTypeSizeRe.FindStringSubmatch(typeName)
	if match == nil {
		return 0
	}

	gigabytes, err := strconv.ParseUint(match[1], 10, 32)
	if err != nil {
		return 0
	}

	return gigabytes << 30
}

// validateVGPU checks the vGPU host entries. migGPUs holds the GPUs that
// carry a MIG topology: the demo keeps the two apart, so one GPU's series
// tell one story.
func (c *extrasConfig) validateVGPU(migGPUs map[int]bool) error {
	seenGPU := map[int]bool{}

	for _, gpu := range c.VGPU {
		if gpu.GPU < 0 {
			return fmt.Errorf("vgpu entry has a negative gpu index %d", gpu.GPU)
		}

		if seenGPU[gpu.GPU] {
			return fmt.Errorf("duplicate vgpu entry for gpu %d", gpu.GPU)
		}

		seenGPU[gpu.GPU] = true

		if migGPUs[gpu.GPU] {
			return fmt.Errorf("gpu %d has both a mig and a vgpu entry", gpu.GPU)
		}

		if err := validateVGPUHost(gpu); err != nil {
			return err
		}
	}

	return nil
}

// validateVGPUHost checks one simulated host GPU.
func validateVGPUHost(gpu vgpuGPUConfig) error {
	if gpu.Type == "" {
		return fmt.Errorf("vgpu entry for gpu %d needs a type", gpu.GPU)
	}

	if gpu.MemoryTotalBytes == 0 && vgpuTypeMemoryBytes(gpu.Type) == 0 {
		return fmt.Errorf("vgpu entry for gpu %d: type %q carries no size token, set memory-total-bytes",
			gpu.GPU, gpu.Type)
	}

	if gpu.MaxInstances < 0 {
		return fmt.Errorf("vgpu entry for gpu %d has a negative max-instances", gpu.GPU)
	}

	if gpu.MaxInstances > 0 && len(gpu.Instances) > gpu.MaxInstances {
		return fmt.Errorf("vgpu entry for gpu %d places %d instances, more than max-instances %d allows",
			gpu.GPU, len(gpu.Instances), gpu.MaxInstances)
	}

	return nil
}

// applyVGPUDefaults fills the optional parts of the vGPU host entries.
func (c *extrasConfig) applyVGPUDefaults() {
	for idx := range c.VGPU {
		gpu := &c.VGPU[idx]

		if gpu.MemoryTotalBytes == 0 {
			gpu.MemoryTotalBytes = vgpuTypeMemoryBytes(gpu.Type)
		}

		if gpu.MaxInstances == 0 {
			gpu.MaxInstances = max(len(gpu.Instances), 1)
		}
	}
}

// synthVGPU synthesizes the hypervisor-host vGPU families for the GPUs the
// config simulates as vGPU hosts: the capacity of each, and the identity,
// memory and utilization of every vGPU placed on it. Unlike the MIG activity
// ratios, vGPU utilization is the driver's latest sample rather than a
// window between two collections, so it is served from the first cycle. A
// host GPU also reports the host vGPU virtualization mode, because a real
// GPU never serves vGPUs while reporting any other.
func (b *Backend) synthVGPU(uuids []string, extras *extrasConfig, reading *collect.Reading) {
	hosts := map[string]bool{}

	for _, gpu := range extras.VGPU {
		if gpu.GPU < 0 || gpu.GPU >= len(uuids) {
			continue
		}

		parent := uuids[gpu.GPU]
		hosts[parent] = true

		reading.Extras.VGPUCapacity = append(reading.Extras.VGPUCapacity, collect.VGPUCapacity{
			UUID:      parent,
			Instances: uint64(len(gpu.Instances)),
		})

		for slot, instance := range gpu.Instances {
			reading.Extras.VGPUInstances = append(reading.Extras.VGPUInstances,
				b.synthVGPUInstance(parent, slot, gpu, instance))
		}
	}

	for idx := range reading.Extras.VirtualizationModes {
		if hosts[reading.Extras.VirtualizationModes[idx].UUID] {
			reading.Extras.VirtualizationModes[idx].Mode = virtualizationModeHostVGPU
		}
	}
}

// synthVGPUInstance synthesizes one vGPU: the busy one runs hot and fills
// most of its framebuffer, the rest idle. Used memory never exceeds the
// type's framebuffer size.
func (b *Backend) synthVGPUInstance(
	parent string,
	slot int,
	gpu vgpuGPUConfig,
	instance vgpuInstanceConfig,
) collect.VGPUInstance {
	usedShare := rangeCfg{Min: 0.02, Max: 0.10}
	activity := rangeCfg{Min: 0, Max: 0.05}

	if instance.Busy {
		usedShare = rangeCfg{Min: 0.55, Max: 0.90}
		activity = rangeCfg{Min: 0.70, Max: 1.0}
	}

	value := func(rng rangeCfg) *float64 {
		return new(b.rng.draw(rng))
	}

	total := gpu.MemoryTotalBytes
	used := uint64(b.rng.draw(usedShare) * float64(total))

	//nolint:gosec // G115: validation rejects a negative max-instances
	maxInstances := uint64(gpu.MaxInstances)

	return collect.VGPUInstance{
		ParentUUID:  parent,
		UUID:        vgpuDemoUUID(parent, slot, "vgpu"),
		ID:          vgpuDemoID(parent, slot),
		VMUUID:      vgpuDemoUUID(parent, slot, "vm"),
		Type:        gpu.Type,
		MdevUUID:    vgpuDemoUUID(parent, slot, "mdev"),
		MemoryTotal: &total,
		MemoryUsed:  &used,

		TypeMaxInstances: &maxInstances,

		Licensed: new(true),
		Utilization: &collect.VGPUUtilization{
			GPURatio:     value(activity),
			MemoryRatio:  value(rangeCfg{Min: activity.Min * 0.6, Max: activity.Max * 0.9}),
			EncoderRatio: new(0.0),
			DecoderRatio: new(0.0),
			JPEGRatio:    new(0.0),
			OFARatio:     new(0.0),
		},
	}
}

// vgpuDemoUUID derives a stable uuid for one aspect of a simulated vGPU (its
// own, its VM's, its mediated device's) from the placement, so the series
// keep their identity across cycles and restarts.
func vgpuDemoUUID(parent string, slot int, kind string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s/%d/%s", parent, slot, kind))

	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

// vgpuDemoID derives a stable numeric vGPU instance id, the shape the driver
// hands out.
func vgpuDemoID(parent string, slot int) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s/%d/id", parent, slot))

	return strconv.FormatUint(uint64(binary.BigEndian.Uint32(sum[0:4])), 10)
}
