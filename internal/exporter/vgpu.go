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
	typeMax     *prometheus.Desc
}

// all lists the bundled descriptors, for Describe.
func (v *vgpuDescs) all() []*prometheus.Desc {
	if v == nil {
		return nil
	}

	return []*prometheus.Desc{
		v.info, v.memTotal, v.memUsed, v.licensed,
		v.utilGPU, v.utilMemory, v.utilEncoder, v.utilDecoder, v.utilJPEG, v.utilOFA,
		v.instances, v.typeMax,
	}
}

// newVGPUDescs builds the hypervisor-host vGPU descriptors, nil when the
// feature is disabled. The per-instance value series carry the VM uuid next
// to the vGPU's own, so a guest's series are selectable without a join
// against the info series.
func newVGPUDescs(prefix string, enabled bool) *vgpuDescs {
	if !enabled {
		return nil
	}

	instanceDesc := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "vgpu_instance_"+name),
			help,
			[]string{uuidLabel, "vgpu_uuid", "vm_uuid"},
			nil)
	}

	utilDesc := func(engine, help string) *prometheus.Desc {
		return instanceDesc("utilization_"+engine+"_ratio",
			help+" As the host driver reports it over the last few seconds, "+
				"absent when it returns no reading for the vGPU.")
	}

	descs := newVGPUCapacityDescs(prefix)

	descs.info = prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "vgpu_instance_info"),
		"A metric with a constant '1' value labeled by the identity of a vGPU active on "+
			"this hypervisor host: the physical GPU's uuid, the vGPU's own uuid and "+
			"driver id, the uuid of the VM it is attached to, its vGPU type and its "+
			"mediated device uuid.",
		[]string{uuidLabel, "vgpu_uuid", "vgpu_id", "vm_uuid", "type", "mdev_uuid"},
		nil)
	descs.memTotal = instanceDesc("memory_total_bytes",
		"Framebuffer size of the vGPU, fixed by its vGPU type.")
	descs.memUsed = instanceDesc("memory_used_bytes",
		"Framebuffer the guest currently uses on the vGPU.")
	descs.licensed = instanceDesc("licensed",
		"Whether the vGPU's guest currently holds a vGPU license (1 = licensed, 0 = not). "+
			"Absent while the guest runs no NVIDIA driver.")
	descs.utilGPU = utilDesc("gpu", "Fraction of time the vGPU's graphics/compute engines were busy.")
	descs.utilMemory = utilDesc("memory", "Fraction of time the vGPU's framebuffer was being read or written.")
	descs.utilEncoder = utilDesc("encoder", "Fraction of time the vGPU's video encoder was busy.")
	descs.utilDecoder = utilDesc("decoder", "Fraction of time the vGPU's video decoder was busy.")
	descs.utilJPEG = utilDesc("jpeg", "Fraction of time the vGPU's JPEG engine was busy.")
	descs.utilOFA = utilDesc("ofa", "Fraction of time the vGPU's optical flow accelerator was busy.")

	return descs
}

// newVGPUCapacityDescs builds the per-GPU vGPU capacity descriptors.
func newVGPUCapacityDescs(prefix string) *vgpuDescs {
	return &vgpuDescs{
		instances: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "vgpu_instances"),
			"Number of vGPUs active on the hypervisor host GPU.",
			[]string{uuidLabel},
			nil),
		typeMax: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "vgpu_type_max_instances"),
			"Maximum number of vGPUs of this vGPU type the hypervisor host GPU can host. "+
				"Exported for the vGPU types that have a vGPU active on the GPU.",
			[]string{uuidLabel, "type"},
			nil),
	}
}

// renderVGPUExtras emits the hypervisor-host vGPU families. Every series is
// emitted at most once: a repeated instance, GPU or type keeps its first
// reading, because a duplicate series would fail the whole scrape.
func (e *GPUExporter) renderVGPUExtras(metricCh chan<- prometheus.Metric, extras collect.Extras) {
	if e.vgpuDescs == nil {
		return
	}

	emitted := map[string]bool{}
	emittedTypes := map[string]bool{}

	for _, instance := range extras.VGPUInstances {
		key := instance.ParentUUID + "/" + instance.UUID
		if emitted[key] {
			continue
		}

		emitted[key] = true

		e.renderVGPUInstance(metricCh, instance)

		// the type limit is a property of the (GPU, type) pair, read through
		// the vGPUs of that type: an unnamed type has no label to carry it
		typeKey := instance.ParentUUID + "/" + instance.Type
		if instance.Type == "" || instance.TypeMaxInstances == nil || emittedTypes[typeKey] {
			continue
		}

		emittedTypes[typeKey] = true

		e.sendLabeledGauge(metricCh, e.vgpuDescs.typeMax, float64(*instance.TypeMaxInstances),
			instance.ParentUUID, instance.Type)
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
// memory and utilization values the host driver could report.
func (e *GPUExporter) renderVGPUInstance(metricCh chan<- prometheus.Metric, instance collect.VGPUInstance) {
	e.sendLabeledGauge(metricCh, e.vgpuDescs.info, 1,
		instance.ParentUUID, instance.UUID, instance.ID, instance.VMUUID, instance.Type, instance.MdevUUID)

	labels := []string{instance.ParentUUID, instance.UUID, instance.VMUUID}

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
