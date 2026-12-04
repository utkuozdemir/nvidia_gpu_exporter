package exporter

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
)

// vgpuDescs bundles the hypervisor-host vGPU descriptors, nil as a whole when
// the feature is off.
type vgpuDescs struct {
	info        *prometheus.Desc
	memTotal    *prometheus.Desc
	memUsed     *prometheus.Desc
	licensed    *prometheus.Desc
	utilGPU     *prometheus.Desc
	utilMemory  *prometheus.Desc
	utilEncoder *prometheus.Desc
	utilDecoder *prometheus.Desc
	utilJPEG    *prometheus.Desc
	utilOFA     *prometheus.Desc
	instances   *prometheus.Desc
}

// all lists the bundled descriptors, for Describe.
func (v *vgpuDescs) all() []*prometheus.Desc {
	if v == nil {
		return nil
	}

	return []*prometheus.Desc{
		v.info, v.memTotal, v.memUsed, v.licensed,
		v.utilGPU, v.utilMemory, v.utilEncoder, v.utilDecoder, v.utilJPEG, v.utilOFA,
		v.instances,
	}
}

// newVGPUDescs builds the hypervisor-host vGPU descriptors, nil when disabled.
// Value series use (uuid, vgpu_uuid) to match the MIG families, while vm_id
// and type stay on vgpu_info.
func newVGPUDescs(prefix string, enabled bool) *vgpuDescs {
	if !enabled {
		return nil
	}

	valueLabels := []string{uuidLabel, "vgpu_uuid"}

	valueDesc := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "vgpu_"+name),
			help,
			valueLabels,
			nil)
	}

	utilDesc := func(engine, help string) *prometheus.Desc {
		return valueDesc("utilization_"+engine+"_ratio",
			help+" Reported over the last few seconds, absent when the driver returns no reading.")
	}

	return &vgpuDescs{
		info: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "vgpu_info"),
			"Constant '1' gauge with the physical GPU UUID, vGPU UUID, VM ID, and vGPU profile name.",
			[]string{uuidLabel, "vgpu_uuid", "vm_id", "type"},
			nil),
		memTotal: valueDesc("memory_total_bytes",
			"Total framebuffer size of the vGPU profile in bytes."),
		memUsed: valueDesc("memory_used_bytes",
			"Framebuffer memory currently used by the guest on the vGPU in bytes."),
		licensed: valueDesc("licensed",
			"Whether the vGPU guest holds a vGPU license (1 = licensed, 0 = unlicensed). "+
				"Absent when the driver reports no license state."),
		utilGPU:     utilDesc("gpu", "Fraction of time the vGPU graphics/compute engines were busy."),
		utilMemory:  utilDesc("memory", "Fraction of time the vGPU framebuffer was read or written."),
		utilEncoder: utilDesc("encoder", "Fraction of time the vGPU video encoder was busy."),
		utilDecoder: utilDesc("decoder", "Fraction of time the vGPU video decoder was busy."),
		utilJPEG:    utilDesc("jpeg", "Fraction of time the vGPU JPEG engine was busy."),
		utilOFA:     utilDesc("ofa", "Fraction of time the vGPU optical flow accelerator was busy."),
		instances: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "vgpu_instances"),
			"Number of active vGPUs on the hypervisor host GPU.",
			[]string{uuidLabel},
			nil),
	}
}

// renderVGPUExtras emits the hypervisor-host vGPU families. Every series is
// emitted at most once: a repeated instance or GPU keeps its first reading,
// because a duplicate series would fail the whole scrape.
func (e *GPUExporter) renderVGPUExtras(metricCh chan<- prometheus.Metric, extras collect.Extras) {
	if e.vgpuDescs == nil {
		return
	}

	emitted := map[string]bool{}

	for _, instance := range extras.VGPUInstances {
		key := instance.ParentUUID + "/" + instance.UUID
		if emitted[key] {
			continue
		}

		emitted[key] = true

		e.renderVGPUInstance(metricCh, instance)
	}

	emittedGPUs := map[string]bool{}

	for _, capacity := range extras.VGPUCapacity {
		if emittedGPUs[capacity.UUID] {
			continue
		}

		emittedGPUs[capacity.UUID] = true

		e.sendConstWithUUID(metricCh, e.vgpuDescs.instances, prometheus.GaugeValue,
			float64(capacity.Instances), capacity.UUID)
	}
}

// renderVGPUInstance emits one vGPU's info series, then whichever of its
// memory, license and utilization values the host driver could report.
func (e *GPUExporter) renderVGPUInstance(metricCh chan<- prometheus.Metric, instance collect.VGPUInstance) {
	e.sendLabeledGauge(metricCh, e.vgpuDescs.info, 1,
		instance.ParentUUID, instance.UUID, instance.VMID, instance.Type)

	labels := []string{instance.ParentUUID, instance.UUID}

	if instance.MemoryTotal != nil {
		e.sendLabeledGauge(metricCh, e.vgpuDescs.memTotal, float64(*instance.MemoryTotal), labels...)
	}

	if instance.MemoryUsed != nil {
		e.sendLabeledGauge(metricCh, e.vgpuDescs.memUsed, float64(*instance.MemoryUsed), labels...)
	}

	if instance.Licensed != nil {
		e.sendLabeledGauge(metricCh, e.vgpuDescs.licensed, boolToFloat64(*instance.Licensed), labels...)
	}

	util := instance.Utilization
	if util == nil {
		return
	}

	for _, entry := range []struct {
		desc  *prometheus.Desc
		value *float64
	}{
		{e.vgpuDescs.utilGPU, util.GPURatio},
		{e.vgpuDescs.utilMemory, util.MemoryRatio},
		{e.vgpuDescs.utilEncoder, util.EncoderRatio},
		{e.vgpuDescs.utilDecoder, util.DecoderRatio},
		{e.vgpuDescs.utilJPEG, util.JPEGRatio},
		{e.vgpuDescs.utilOFA, util.OFARatio},
	} {
		if entry.value == nil {
			continue
		}

		e.sendLabeledGauge(metricCh, entry.desc, *entry.value, labels...)
	}
}
