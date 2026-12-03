package exporter_test

import (
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/exporter"
)

const (
	vgpuTypeHalf = "NVIDIA L40S-24Q"
	vgpuMemTotal = 24 << 30
	vgpuMemUsed  = 18 << 30
)

// vgpuExtras is one host GPU carrying two vGPUs: a busy one with a full
// reading, and one whose guest has no driver loaded, so the host has identity
// and memory for it but no utilization sample.
func vgpuExtras() collect.Extras {
	ratio := func(v float64) *float64 { return &v }

	return collect.Extras{
		VGPUInstances: []collect.VGPUInstance{
			{
				ParentUUID: "abc", UUID: "vgpu-a", ID: "1001", VMUUID: "vm-a",
				Type: vgpuTypeHalf, MdevUUID: "mdev-a",
				MemoryTotal: new(uint64(vgpuMemTotal)), MemoryUsed: new(uint64(vgpuMemUsed)),
				TypeMaxInstances: new(uint64(2)),
				Licensed:         new(true),
				Utilization: &collect.VGPUUtilization{
					GPURatio: ratio(0.84), MemoryRatio: ratio(0.76),
					EncoderRatio: ratio(0), DecoderRatio: ratio(0),
					// JPEG and OFA deliberately nil: a per-engine gap must
					// render nothing
				},
			},
			{
				ParentUUID: "abc", UUID: "vgpu-b", ID: "1002", VMUUID: "vm-b",
				Type:        vgpuTypeHalf,
				MemoryTotal: new(uint64(vgpuMemTotal)), MemoryUsed: new(uint64(0)),
				TypeMaxInstances: new(uint64(2)),
			},
		},
		VGPUCapacity: []collect.VGPUCapacity{{UUID: "abc", Instances: 2}},
	}
}

// metricWithLabel returns the family's one metric carrying the label value.
func metricWithLabel(t *testing.T, family *dto.MetricFamily, name, value string) *dto.Metric {
	t.Helper()

	require.NotNil(t, family)

	var found *dto.Metric

	for _, metric := range family.GetMetric() {
		if labelValue(t, metric, name) != value {
			continue
		}

		require.Nil(t, found, "more than one %s metric with %s=%s", family.GetName(), name, value)

		found = metric
	}

	require.NotNil(t, found, "no %s metric with %s=%s", family.GetName(), name, value)

	return found
}

func TestVGPUInstanceRendering(t *testing.T) {
	t.Parallel()

	exp := newExtrasExporter(t, exporter.Features{VGPU: true}, extrasSnapshot(gpuTable("GPU-ABC"), vgpuExtras()))
	families := gatherFamilies(t, exp)

	info := families["aaa_vgpu_instance_info"]
	require.NotNil(t, info)
	require.Len(t, info.GetMetric(), 2)

	busy := metricWithLabel(t, info, "vgpu_uuid", "vgpu-a")
	assertFloat(t, 1, busy.GetGauge().GetValue())
	assert.Equal(t, "abc", labelValue(t, busy, "uuid"))
	assert.Equal(t, "1001", labelValue(t, busy, "vgpu_id"))
	assert.Equal(t, "vm-a", labelValue(t, busy, "vm_uuid"))
	assert.Equal(t, vgpuTypeHalf, labelValue(t, busy, "type"))
	assert.Equal(t, "mdev-a", labelValue(t, busy, "mdev_uuid"))

	idle := metricWithLabel(t, info, "vgpu_uuid", "vgpu-b")
	assert.Empty(t, labelValue(t, idle, "mdev_uuid"))

	total := metricWithLabel(t, families["aaa_vgpu_instance_memory_total_bytes"], "vgpu_uuid", "vgpu-a")
	assertFloat(t, vgpuMemTotal, total.GetGauge().GetValue())
	assert.Equal(t, "abc", labelValue(t, total, "uuid"))
	assert.Equal(t, "vm-a", labelValue(t, total, "vm_uuid"))

	used := families["aaa_vgpu_instance_memory_used_bytes"]
	assertFloat(t, vgpuMemUsed, metricWithLabel(t, used, "vgpu_uuid", "vgpu-a").GetGauge().GetValue())
	// a guest using no framebuffer reports a real zero, not an absence
	assertFloat(t, 0, metricWithLabel(t, used, "vgpu_uuid", "vgpu-b").GetGauge().GetValue())

	// the guest without a driver has no license state: absent, never 0
	licensed := families["aaa_vgpu_instance_licensed"]
	require.NotNil(t, licensed)
	require.Len(t, licensed.GetMetric(), 1)
	assertFloat(t, 1, metricWithLabel(t, licensed, "vgpu_uuid", "vgpu-a").GetGauge().GetValue())
	assert.Equal(t, "vm-a", labelValue(t, licensed.GetMetric()[0], "vm_uuid"))
}

func TestVGPUUnlicensedGuestRendersZero(t *testing.T) {
	t.Parallel()

	extras := vgpuExtras()
	extras.VGPUInstances[0].Licensed = new(false)

	exp := newExtrasExporter(t, exporter.Features{VGPU: true}, extrasSnapshot(gpuTable("GPU-ABC"), extras))
	families := gatherFamilies(t, exp)

	licensed := families["aaa_vgpu_instance_licensed"]
	require.NotNil(t, licensed)
	assertFloat(t, 0, metricWithLabel(t, licensed, "vgpu_uuid", "vgpu-a").GetGauge().GetValue())
}

func TestVGPUUtilizationRendering(t *testing.T) {
	t.Parallel()

	exp := newExtrasExporter(t, exporter.Features{VGPU: true}, extrasSnapshot(gpuTable("GPU-ABC"), vgpuExtras()))
	families := gatherFamilies(t, exp)

	for name, want := range map[string]float64{
		"aaa_vgpu_instance_utilization_gpu_ratio":     0.84,
		"aaa_vgpu_instance_utilization_memory_ratio":  0.76,
		"aaa_vgpu_instance_utilization_encoder_ratio": 0,
		"aaa_vgpu_instance_utilization_decoder_ratio": 0,
	} {
		family := families[name]
		require.NotNil(t, family, name)
		// only the vGPU with a sample is rendered: the driverless guest
		// must not be zero-filled
		require.Len(t, family.GetMetric(), 1, name)

		metric := metricWithLabel(t, family, "vgpu_uuid", "vgpu-a")
		assertFloat(t, want, metric.GetGauge().GetValue())
		assert.Equal(t, "abc", labelValue(t, metric, "uuid"))
		assert.Equal(t, "vm-a", labelValue(t, metric, "vm_uuid"))
	}

	assert.NotContains(t, families, "aaa_vgpu_instance_utilization_jpeg_ratio")
	assert.NotContains(t, families, "aaa_vgpu_instance_utilization_ofa_ratio")
}

func TestVGPUCapacityRendering(t *testing.T) {
	t.Parallel()

	exp := newExtrasExporter(t, exporter.Features{VGPU: true}, extrasSnapshot(gpuTable("GPU-ABC"), vgpuExtras()))
	families := gatherFamilies(t, exp)

	instances := families["aaa_vgpu_instances"]
	require.NotNil(t, instances)
	require.Len(t, instances.GetMetric(), 1)
	assertFloat(t, 2, instances.GetMetric()[0].GetGauge().GetValue())
	assert.Equal(t, "abc", labelValue(t, instances.GetMetric()[0], "uuid"))

	// both vGPUs are of one type, so the GPU has one limit series, and no
	// series for the types nothing on the GPU uses
	maxInstances := families["aaa_vgpu_type_max_instances"]
	require.NotNil(t, maxInstances)
	require.Len(t, maxInstances.GetMetric(), 1)
	assertFloat(t, 2, metricWithLabel(t, maxInstances, "type", vgpuTypeHalf).GetGauge().GetValue())
	assert.Equal(t, "abc", labelValue(t, maxInstances.GetMetric()[0], "uuid"))

	assert.NotContains(t, families, "aaa_vgpu_type_creatable")
}

func TestVGPUTypeLimitNeedsNameAndValue(t *testing.T) {
	t.Parallel()

	// a vGPU whose type name or limit could not be read contributes no limit
	// series, and still renders as an instance
	extras := vgpuExtras()
	extras.VGPUInstances[0].Type = ""
	extras.VGPUInstances[1].TypeMaxInstances = nil

	exp := newExtrasExporter(t, exporter.Features{VGPU: true}, extrasSnapshot(gpuTable("GPU-ABC"), extras))
	families := gatherFamilies(t, exp)

	require.Len(t, families["aaa_vgpu_instance_info"].GetMetric(), 2)
	assert.NotContains(t, families, "aaa_vgpu_type_max_instances")
}

func TestVGPUCapacityWithoutInstances(t *testing.T) {
	t.Parallel()

	// a host vGPU GPU with nothing placed on it reports a real zero count
	extras := collect.Extras{VGPUCapacity: []collect.VGPUCapacity{{UUID: "abc"}}}

	exp := newExtrasExporter(t, exporter.Features{VGPU: true}, extrasSnapshot(gpuTable("GPU-ABC"), extras))
	families := gatherFamilies(t, exp)

	instances := families["aaa_vgpu_instances"]
	require.NotNil(t, instances)
	assertFloat(t, 0, instances.GetMetric()[0].GetGauge().GetValue())

	assert.NotContains(t, families, "aaa_vgpu_instance_info")
	assert.NotContains(t, families, "aaa_vgpu_type_max_instances")
}

func TestVGPUDuplicatesRenderedOnce(t *testing.T) {
	t.Parallel()

	// two entries for one series would fail the whole scrape, so a repeated
	// instance or type keeps its first reading and the scrape survives
	extras := vgpuExtras()
	extras.VGPUInstances = append(extras.VGPUInstances, extras.VGPUInstances[0])
	// a second vGPU of the same type reporting a different limit must not
	// produce a second limit series
	extras.VGPUInstances[1].TypeMaxInstances = new(uint64(9))
	extras.VGPUCapacity = append(extras.VGPUCapacity, collect.VGPUCapacity{UUID: "abc", Instances: 7})

	exp := newExtrasExporter(t, exporter.Features{VGPU: true}, extrasSnapshot(gpuTable("GPU-ABC"), extras))
	families := gatherFamilies(t, exp)

	require.Len(t, families["aaa_vgpu_instance_info"].GetMetric(), 2)
	require.Len(t, families["aaa_vgpu_instances"].GetMetric(), 1)
	assertFloat(t, 2, families["aaa_vgpu_instances"].GetMetric()[0].GetGauge().GetValue())
	assertFloat(t, 2,
		metricWithLabel(t, families["aaa_vgpu_type_max_instances"], "type", vgpuTypeHalf).GetGauge().GetValue())
}

func TestVGPUSuppressedWhenFeatureOff(t *testing.T) {
	t.Parallel()

	exp := newExtrasExporter(t, exporter.Features{}, extrasSnapshot(gpuTable("GPU-ABC"), vgpuExtras()))

	for name := range gatherFamilies(t, exp) {
		assert.NotContains(t, name, "vgpu", "family %s rendered with the feature off", name)
	}
}
