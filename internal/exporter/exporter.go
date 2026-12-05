package exporter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvidiasmi"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/util"
)

const DefaultPrefix = "nvidia_smi"

// ExitCodeMetric names the per-backend collection status metric. The exec
// backend reports the process exit code; the nvml backend has no process, so
// it reports the NVML return code under a different name rather than
// silently changing an established metric's meaning.
type ExitCodeMetric struct {
	Name string
	Help string
}

// ExecExitCodeMetric is the exec backend's collection status metric.
var ExecExitCodeMetric = ExitCodeMetric{
	Name: "command_exit_code",
	Help: "Exit code of the most recent nvidia-smi run",
}

// NVMLReturnCodeMetric is the nvml backend's collection status metric.
var NVMLReturnCodeMetric = ExitCodeMetric{
	Name: "nvml_return_code",
	Help: "NVML return code of the most recent collection (0 = success)",
}

// GPU and MIG identity labels shared across metric descriptors.
const (
	uuidLabel              = "uuid"
	gpuInstanceIDLabel     = "gpu_instance_id"
	computeInstanceIDLabel = "compute_instance_id"
)

// computeAppLabels is the base label set on the per-process metrics.
var computeAppLabels = []string{uuidLabel, "pid", "process_name"}

// appLabelNames returns the label names for per-process descriptors, appending
// the opt-in MIG and workload identity labels in a fixed order.
func appLabelNames(migLabels, identityLabels bool) []string {
	labels := slices.Clone(computeAppLabels)
	if migLabels {
		labels = append(labels, gpuInstanceIDLabel, computeInstanceIDLabel)
	}

	if identityLabels {
		labels = append(labels, "container_id", "systemd_unit")
	}

	return labels
}

// invalidNameCharRuns matches runs of characters that are not legal in a
// classic Prometheus metric name. Matching whole runs keeps a legal
// underscore a driver put in a field name untouched: collapsing those would
// rename an established series on a driver the corpus does not record.
var invalidNameCharRuns = regexp.MustCompile(`[^a-zA-Z0-9_:]+`)

// knownUnitSuffixes maps the unit suffixes nvidia-smi appends to returned
// field names onto metric name suffixes and value multipliers. A returned
// unit missing here derives a best-effort name that warns on every startup
// and may be renamed once a proper mapping is added, so a new unit belongs
// in this table.
var knownUnitSuffixes = []struct {
	suffix     string
	nameSuffix string
	multiplier float64
}{
	{suffix: " [W]", nameSuffix: "_watts", multiplier: 1},
	{suffix: " [MHz]", nameSuffix: "_clock_hz", multiplier: 1000000},
	{suffix: " [MiB]", nameSuffix: "_bytes", multiplier: 1048576},
	{suffix: " [%]", nameSuffix: "_ratio", multiplier: 0.01},
	{suffix: " [us]", nameSuffix: "_seconds", multiplier: 0.000001},
	{suffix: " [ms]", nameSuffix: "_seconds", multiplier: 0.001},
	{suffix: " [seconds]", nameSuffix: "_seconds", multiplier: 1},
	{suffix: " [W/s]", nameSuffix: "_watts_per_second", multiplier: 1},
}

// Features selects the conditionally-described metric families. Each one
// follows the compute-apps precedent: its descriptors exist only when the
// feature is enabled, so Describe and Collect stay consistent and a disabled
// feature leaves no trace in the output.
type Features struct {
	// ComputeApps enables the compute per-process metric families.
	ComputeApps bool
	// GraphicsApps enables the graphics per-process metric families
	// (--collect.graphics-apps).
	GraphicsApps bool
	// ComputeAppMIGLabels adds the MIG attribution labels to the
	// per-process metrics (--collect.compute-apps-mig).
	ComputeAppMIGLabels bool
	// ComputeAppIdentityLabels adds the workload identity labels
	// (container_id, systemd_unit) to the per-process metrics
	// (--collect.compute-apps-identity).
	ComputeAppIdentityLabels bool
	// PCIeThroughput enables the per-GPU PCIe throughput gauges (nvml
	// backend, --collect.pcie-throughput).
	PCIeThroughput bool
	// PCIeReplays enables the per-GPU PCIe replay and replay-rollover
	// counters (nvml backend).
	PCIeReplays bool
	// NVLink enables the per-GPU aggregate NVLink throughput counters
	// (nvml backend).
	NVLink bool
	// GPM enables the whole-GPU GPM activity ratios (nvml backend).
	GPM bool
	// Energy enables the per-GPU cumulative energy counter (nvml backend).
	Energy bool
	// MIG enables the per-MIG-instance metric families (nvml backend).
	MIG bool
	// XIDEvents enables the XID error counter families (nvml backend). The
	// values come from the XIDSource passed to New, not from the snapshot.
	XIDEvents bool
	// Fans enables the per-fan current ratio, target ratio and RPM gauges.
	Fans bool
	// BAR1 enables the per-GPU BAR1 memory usage gauges.
	BAR1 bool
	// TemperatureThresholds enables the per-GPU thermal threshold gauges.
	TemperatureThresholds bool
	// TemperatureTLimitThresholds enables the per-GPU signed T.Limit thermal
	// threshold gauges (Ada and newer).
	TemperatureTLimitThresholds bool
	// PowerSource enables the per-GPU power source gauge.
	PowerSource bool
	// PCIeErrors enables the per-GPU PCIe AER and L0-to-recovery counters.
	PCIeErrors bool
	// C2CLinks enables the per-GPU C2C link count gauges.
	C2CLinks bool
	// PerfPolicyViolations enables the per-GPU performance-policy throttle
	// violation duration counters.
	PerfPolicyViolations bool
	// RepairStatus enables the per-GPU hardware repair-pending and
	// unrepairable memory status gauges.
	RepairStatus bool
	// VirtualizationMode enables the per-GPU virtualization mode gauge.
	VirtualizationMode bool
	// PowerMizerMode enables the per-GPU PowerMizer mode gauge.
	PowerMizerMode bool
	// PCIeRuntimePM enables the per-GPU Linux sysfs PCIe runtime PM residency
	// counters.
	PCIeRuntimePM bool
	// VGPU enables the hypervisor-host vGPU instance and capacity families
	// (nvml backend).
	VGPU bool
	// SlurmJobs enables the per-job Slurm allocation info gauge
	// (--collect.slurm-jobs-dir).
	SlurmJobs bool
}

// XIDSource serves the cumulative XID error counts and watcher status. It is
// read at scrape time, independently of the collection pipeline, so the
// counters stay visible while collections fail (which is exactly when XIDs
// happen). The implementation must be safe for concurrent use.
type XIDSource interface {
	XIDCounts() []collect.XIDCounter
	MIGXIDCounts() []collect.MIGXIDCounter
	XIDWatcherEnabled() bool
}

// GPUExporter renders the latest collection as Prometheus metrics. It is
// agnostic to how the reading is produced: the source may collect inline on
// each scrape or serve a cached result from background collection.
type GPUExporter struct {
	prefix                string
	fields                nvidiasmi.ResolvedFields
	qFieldToMetricInfoMap map[nvidiasmi.QField]MetricInfo
	source                collect.Source
	failedScrapesDesc     *prometheus.Desc
	exitCodeDesc          *prometheus.Desc
	collectSuccessDesc    *prometheus.Desc
	collectTimestampDesc  *prometheus.Desc
	collectDurationDesc   *prometheus.Desc
	gpuInfoDesc           *prometheus.Desc
	computeAppDescs       *appDescs
	graphicsAppDescs      *appDescs
	pcieTxDesc            *prometheus.Desc
	pcieRxDesc            *prometheus.Desc
	pcieReplaysDesc       *prometheus.Desc
	pcieRolloversDesc     *prometheus.Desc
	nvlinkTxDesc          *prometheus.Desc
	nvlinkRxDesc          *prometheus.Desc
	nvlinkLinkDescs       *nvlinkLinkDescs
	gpmDescs              *gpmDescs
	energyDesc            *prometheus.Desc
	migDescs              *migDescs
	fanDescs              *fanDescs
	bar1Descs             *bar1Descs
	tempThresholdDescs    *tempThresholdDescs
	tlimitThresholdDescs  *tlimitThresholdDescs
	powerSourceDesc       *prometheus.Desc
	pcieErrorDescs        *pcieErrorDescs
	c2cLinkDescs          *c2cLinkDescs
	perfPolicyDescs       *perfPolicyDescs
	repairDescs           *repairDescs
	virtModeDesc          *prometheus.Desc
	powerMizerDesc        *prometheus.Desc
	pcieRuntimePMDescs    *pcieRuntimePMDescs
	vgpuDescs             *vgpuDescs
	slurmJobInfoDesc      *prometheus.Desc
	appMIGLabels          bool
	appIdentityLabels     bool
	xids                  XIDSource
	xidCountDesc          *prometheus.Desc
	xidTimestampDesc      *prometheus.Desc
	migXIDCountDesc       *prometheus.Desc
	migXIDTimestampDesc   *prometheus.Desc
	xidWatcherDesc        *prometheus.Desc
	logger                *slog.Logger
	ctx                   context.Context //nolint:containedctx
}

// appDescs bundles the descriptors of a per-process metric family (compute or
// graphics), nil as a whole when the feature is off.
type appDescs struct {
	info        *prometheus.Desc
	memory      *prometheus.Desc
	smUtil      *prometheus.Desc
	memoryUtil  *prometheus.Desc
	encoderUtil *prometheus.Desc
	decoderUtil *prometheus.Desc
	jpegUtil    *prometheus.Desc
	ofaUtil     *prometheus.Desc
	count       *prometheus.Desc
	success     *prometheus.Desc
}

func (a *appDescs) all() []*prometheus.Desc {
	if a == nil {
		return nil
	}

	return []*prometheus.Desc{
		a.info, a.memory,
		a.smUtil, a.memoryUtil, a.encoderUtil, a.decoderUtil,
		a.jpegUtil, a.ofaUtil,
		a.count, a.success,
	}
}

// gpmDescs bundles the whole-GPU GPM activity descriptors, nil as a whole when
// the feature is off.
type gpmDescs struct {
	graphicsActivity *prometheus.Desc
	smActivity       *prometheus.Desc
	smOccupancy      *prometheus.Desc
	tensorActivity   *prometheus.Desc
	dramBwUtil       *prometheus.Desc
	integerActivity  *prometheus.Desc
	fp64Activity     *prometheus.Desc
	fp32Activity     *prometheus.Desc
	fp16Activity     *prometheus.Desc
	c2cTx            *prometheus.Desc
	c2cRx            *prometheus.Desc
}

func (g *gpmDescs) all() []*prometheus.Desc {
	if g == nil {
		return nil
	}

	return []*prometheus.Desc{
		g.graphicsActivity, g.smActivity, g.smOccupancy,
		g.tensorActivity, g.dramBwUtil,
		g.integerActivity, g.fp64Activity, g.fp32Activity, g.fp16Activity,
		g.c2cTx, g.c2cRx,
	}
}

// migDescs bundles the per-MIG-instance descriptors, nil as a whole when the
// feature is off.
type migDescs struct {
	info             *prometheus.Desc
	memTotal         *prometheus.Desc
	memUsed          *prometheus.Desc
	memFree          *prometheus.Desc
	memReserved      *prometheus.Desc
	graphicsActivity *prometheus.Desc
	smActivity       *prometheus.Desc
	smOccupancy      *prometheus.Desc
	tensorActivity   *prometheus.Desc
	dramBwUtil       *prometheus.Desc
	integerActivity  *prometheus.Desc
	fp64Activity     *prometheus.Desc
	fp32Activity     *prometheus.Desc
	fp16Activity     *prometheus.Desc
	pcieTx           *prometheus.Desc
	pcieRx           *prometheus.Desc
}

// all lists the bundled descriptors, for Describe.
func (m *migDescs) all() []*prometheus.Desc {
	if m == nil {
		return nil
	}

	return []*prometheus.Desc{
		m.info, m.memTotal, m.memUsed, m.memFree, m.memReserved,
		m.graphicsActivity, m.smActivity, m.smOccupancy, m.tensorActivity,
		m.dramBwUtil, m.integerActivity, m.fp64Activity, m.fp32Activity, m.fp16Activity,
		m.pcieTx, m.pcieRx,
	}
}

type fanDescs struct {
	currentRatio  *prometheus.Desc
	targetRatio   *prometheus.Desc
	rpm           *prometheus.Desc
	controlPolicy *prometheus.Desc
}

func (f *fanDescs) all() []*prometheus.Desc {
	if f == nil {
		return nil
	}

	return []*prometheus.Desc{f.currentRatio, f.targetRatio, f.rpm, f.controlPolicy}
}

type bar1Descs struct {
	total *prometheus.Desc
	used  *prometheus.Desc
	free  *prometheus.Desc
}

func (b *bar1Descs) all() []*prometheus.Desc {
	if b == nil {
		return nil
	}

	return []*prometheus.Desc{b.total, b.used, b.free}
}

type tempThresholdDescs struct {
	shutdown  *prometheus.Desc
	slowdown  *prometheus.Desc
	memoryMax *prometheus.Desc
	gpuMax    *prometheus.Desc
	acoustic  *prometheus.Desc
}

func (t *tempThresholdDescs) all() []*prometheus.Desc {
	if t == nil {
		return nil
	}

	return []*prometheus.Desc{t.shutdown, t.slowdown, t.memoryMax, t.gpuMax, t.acoustic}
}

// New builds the exporter. A metric family whose feature is off in features
// gets nil descriptors: the exporter neither describes nor emits its series.
func New(
	ctx context.Context,
	prefix string,
	fields nvidiasmi.ResolvedFields,
	source collect.Source,
	features Features,
	xids XIDSource,
	exitCodeMetric ExitCodeMetric,
	logger *slog.Logger,
) *GPUExporter {
	qFieldToMetricInfoMap := BuildQFieldToMetricInfoMap(
		prefix, fields.Returned, reservedMetricNames(prefix, exitCodeMetric), logger)

	infoLabels := buildGPUInfoLabels(fields.Info)

	pcieTxDesc, pcieRxDesc := newPCIeDescs(prefix, features.PCIeThroughput)
	pcieReplaysDesc, pcieRolloversDesc := newPCIeReplayDescs(prefix, features.PCIeReplays)
	nvlinkTxDesc, nvlinkRxDesc := newNVLinkDescs(prefix, features.NVLink)

	exp := &GPUExporter{
		ctx:                   ctx,
		prefix:                prefix,
		fields:                fields,
		qFieldToMetricInfoMap: qFieldToMetricInfoMap,
		source:                source,
		computeAppDescs: newAppDescs(
			prefix, "compute", features.ComputeApps,
			features.ComputeAppMIGLabels, features.ComputeAppIdentityLabels),
		graphicsAppDescs: newAppDescs(
			prefix, "graphics", features.GraphicsApps,
			features.ComputeAppMIGLabels, features.ComputeAppIdentityLabels),
		pcieTxDesc:        pcieTxDesc,
		pcieRxDesc:        pcieRxDesc,
		pcieReplaysDesc:   pcieReplaysDesc,
		pcieRolloversDesc: pcieRolloversDesc,
		nvlinkTxDesc:      nvlinkTxDesc,
		nvlinkRxDesc:      nvlinkRxDesc,
		gpmDescs:          newGPMDescs(prefix, features.GPM),
		energyDesc:        newEnergyDesc(prefix, features.Energy),
		migDescs:          newMIGDescs(prefix, features.MIG),
		appMIGLabels:      features.ComputeAppMIGLabels,
		appIdentityLabels: features.ComputeAppIdentityLabels,
		xids:              xids,
		logger:            logger,
		gpuInfoDesc: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "gpu_info"),
			fmt.Sprintf("A metric with a constant '1' value labeled by gpu %s.",
				strings.Join(infoLabels, ", ")),
			infoLabels,
			nil),
	}

	addHardwareExtrasDescs(exp, prefix, features)
	addHealthDescs(exp, prefix, exitCodeMetric)
	addXIDDescs(exp, prefix, features.XIDEvents)

	return exp
}

func buildGPUInfoLabels(infoFields []nvidiasmi.InfoField) []string {
	// cuda_version rides gpu_info but is not a query field: it comes from the
	// collection's extras, so it is appended after the resolved info fields
	// rather than joining them (the qfield schema must not see it)
	infoLabels := make([]string, 0, len(infoFields)+1)
	for _, infoField := range infoFields {
		infoLabels = append(infoLabels, infoField.Label)
	}

	return append(infoLabels, "cuda_version")
}

func addHardwareExtrasDescs(exp *GPUExporter, prefix string, features Features) {
	exp.nvlinkLinkDescs = newNVLinkLinkDescs(prefix, features.NVLink)
	exp.fanDescs = newFanDescs(prefix, features.Fans)
	exp.bar1Descs = newBAR1Descs(prefix, features.BAR1)
	exp.tempThresholdDescs = newTempThresholdDescs(prefix, features.TemperatureThresholds)
	exp.tlimitThresholdDescs = newTLimitThresholdDescs(prefix, features.TemperatureTLimitThresholds)
	exp.powerSourceDesc = newPowerSourceDesc(prefix, features.PowerSource)
	exp.pcieErrorDescs = newPCIeErrorDescs(prefix, features.PCIeErrors)
	exp.c2cLinkDescs = newC2CLinkDescs(prefix, features.C2CLinks)
	exp.perfPolicyDescs = newPerfPolicyDescs(prefix, features.PerfPolicyViolations)
	exp.repairDescs = newRepairDescs(prefix, features.RepairStatus)
	exp.virtModeDesc = newVirtualizationModeDesc(prefix, features.VirtualizationMode)
	exp.powerMizerDesc = newPowerMizerModeDesc(prefix, features.PowerMizerMode)
	exp.pcieRuntimePMDescs = newPCIeRuntimePMDescs(prefix, features.PCIeRuntimePM)
	exp.vgpuDescs = newVGPUDescs(prefix, features.VGPU)
	exp.slurmJobInfoDesc = newSlurmJobInfoDesc(prefix, features.SlurmJobs)
}

func newSlurmJobInfoDesc(prefix string, enabled bool) *prometheus.Desc {
	if !enabled {
		return nil
	}

	return prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "slurm_job_info"),
		"A metric with a constant '1' value linking an active Slurm job to the GPU or MIG device allocated to it.",
		[]string{uuidLabel, gpuInstanceIDLabel, computeInstanceIDLabel, "job_id", "job_user", "job_partition"},
		nil)
}

// addXIDDescs builds the XID error counter descriptors, left nil when the
// feature is disabled.
func addXIDDescs(exp *GPUExporter, prefix string, enabled bool) {
	if !enabled {
		return
	}

	exp.xidCountDesc = prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "xid_errors_total"),
		"Number of XID errors observed on the GPU since the exporter started. "+
			"A series appears when its first event arrives; earlier history cannot be replayed.",
		[]string{uuidLabel, "xid"},
		nil)
	exp.xidTimestampDesc = prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "xid_last_timestamp_seconds"),
		"Unix timestamp of the most recently observed XID error, as received by the exporter "+
			"(the driver events carry no timestamp of their own).",
		[]string{uuidLabel, "xid"},
		nil)
	exp.migXIDCountDesc = prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "mig_xid_errors_total"),
		"Number of MIG-attributed XID errors observed since the exporter started. "+
			"A series appears when its first MIG-scoped event arrives.",
		[]string{uuidLabel, gpuInstanceIDLabel, computeInstanceIDLabel, "xid"},
		nil)
	exp.migXIDTimestampDesc = prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "mig_xid_last_timestamp_seconds"),
		"Unix timestamp of the most recently observed MIG-attributed XID error, as received by the exporter.",
		[]string{uuidLabel, gpuInstanceIDLabel, computeInstanceIDLabel, "xid"},
		nil)
	exp.xidWatcherDesc = prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "xid_watcher_enabled"),
		"Whether the XID event watcher is registered and watching for GPU XID events (1) or not (0).",
		nil,
		nil)
}

// addHealthDescs builds the collection health descriptors.
func addHealthDescs(exp *GPUExporter, prefix string, exitCodeMetric ExitCodeMetric) {
	exp.failedScrapesDesc = prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "failed_scrapes_total"),
		"Number of failed collections",
		nil,
		nil)
	exp.exitCodeDesc = prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", exitCodeMetric.Name),
		exitCodeMetric.Help,
		nil,
		nil)
	exp.collectSuccessDesc = prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "last_collect_success"),
		"Whether the most recent collection succeeded (1) or not (0)",
		nil,
		nil)
	exp.collectTimestampDesc = prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "last_collect_success_timestamp_seconds"),
		"Unix timestamp of the most recent successful collection",
		nil,
		nil)
	exp.collectDurationDesc = prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "last_collect_duration_seconds"),
		"Duration of the most recent collection",
		nil,
		nil)
}

// newAppDescs builds a per-process metric family's descriptors (info, memory,
// utilization, count, success) for the given kind ("compute" or "graphics"),
// nil when the feature is disabled.
func newAppDescs(prefix, kind string, enabled, migLabels, identityLabels bool) *appDescs {
	if !enabled {
		return nil
	}

	labels := appLabelNames(migLabels, identityLabels)
	utilDesc := func(engine, activity string) *prometheus.Desc {
		return prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", kind+"_app_"+engine+"_utilization_ratio"),
			"Fraction of time the process "+activity+" during the most recent sample period (0 to 1).",
			labels,
			nil,
		)
	}

	return &appDescs{
		info: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", kind+"_app_info"),
			"A metric with a constant '1' value labeled by the identity of a process with a "+kind+" context on a GPU.",
			labels,
			nil),
		memory: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", kind+"_app_used_memory_bytes"),
			"GPU memory used by the process. Absent when the driver cannot report it (e.g. Windows WDDM).",
			labels,
			nil),
		smUtil:      utilDesc("sm", "used the GPU's SMs (3D/compute)"),
		memoryUtil:  utilDesc("memory", "accessed the GPU's framebuffer memory"),
		encoderUtil: utilDesc("encoder", "used the GPU's video encoder"),
		decoderUtil: utilDesc("decoder", "used the GPU's video decoder"),
		jpegUtil:    utilDesc("jpeg", "used the GPU's JPEG engine"),
		ofaUtil:     utilDesc("ofa", "used the GPU's Optical Flow Accelerator"),
		count: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", kind+"_apps"),
			"Number of processes with a "+kind+" context on the GPU.",
			[]string{uuidLabel},
			nil),
		success: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", kind+"_apps_last_collect_success"),
			"Whether the most recent per-process collection succeeded (1) or not (0)",
			nil,
			nil),
	}
}

// newPCIeDescs builds the PCIe throughput descriptors, nil when the feature
// is disabled.
func newPCIeDescs(prefix string, enabled bool) (*prometheus.Desc, *prometheus.Desc) {
	if !enabled {
		return nil, nil
	}

	tx := prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "pcie_throughput_tx_bytes_per_second"),
		"PCIe traffic transmitted by the GPU in bytes per second.",
		[]string{uuidLabel},
		nil)
	rx := prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "pcie_throughput_rx_bytes_per_second"),
		"PCIe traffic received by the GPU in bytes per second.",
		[]string{uuidLabel},
		nil)

	return tx, rx
}

// newPCIeReplayDescs builds the PCIe replay and replay-rollover counter
// descriptors, nil when the feature is disabled.
func newPCIeReplayDescs(prefix string, enabled bool) (*prometheus.Desc, *prometheus.Desc) {
	if !enabled {
		return nil, nil
	}

	replays := prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "pcie_replays_total"),
		"Total PCIe link replays on the GPU since the last GPU reset or driver reload.",
		[]string{uuidLabel},
		nil)
	rollovers := prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "pcie_replay_rollovers_total"),
		"Total PCIe link replay rollovers on the GPU since the last GPU reset or driver reload.",
		[]string{uuidLabel},
		nil)

	return replays, rollovers
}

// newNVLinkDescs builds the aggregate NVLink throughput counter descriptors,
// nil when the feature is disabled.
func newNVLinkDescs(prefix string, enabled bool) (*prometheus.Desc, *prometheus.Desc) {
	if !enabled {
		return nil, nil
	}

	tx := prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "nvlink_tx_bytes_total"),
		"Total bytes transmitted by the GPU across all active NVLink links.",
		[]string{uuidLabel},
		nil)
	rx := prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "nvlink_rx_bytes_total"),
		"Total bytes received by the GPU across all active NVLink links.",
		[]string{uuidLabel},
		nil)

	return tx, rx
}

// newGPMDescs builds the whole-GPU GPM activity descriptors, nil when the
// feature is disabled.
func newGPMDescs(prefix string, enabled bool) *gpmDescs {
	if !enabled {
		return nil
	}

	activityDesc := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", name),
			help+" Computed over the window between the two most recent collections, "+
				"absent on the first collection that sees the GPU.",
			[]string{uuidLabel},
			nil)
	}

	return &gpmDescs{
		graphicsActivity: activityDesc("graphics_activity_ratio",
			"Fraction of time the GPU's graphics/compute engines were active."),
		smActivity: activityDesc("sm_activity_ratio",
			"Fraction of time the GPU's SMs were active."),
		smOccupancy: activityDesc("sm_occupancy_ratio",
			"Fraction of the GPU's resident warp slots that were occupied."),
		tensorActivity: activityDesc("tensor_activity_ratio",
			"Fraction of time the GPU's tensor pipes were active."),
		dramBwUtil: activityDesc("dram_bandwidth_utilization_ratio",
			"Fraction of peak memory bandwidth used by the GPU."),
		integerActivity: activityDesc("integer_activity_ratio",
			"Fraction of time the GPU's integer pipes were active."),
		fp64Activity: activityDesc("fp64_activity_ratio",
			"Fraction of time the GPU's FP64 pipes were active."),
		fp32Activity: activityDesc("fp32_activity_ratio",
			"Fraction of time the GPU's FP32 pipes were active."),
		fp16Activity: activityDesc("fp16_activity_ratio",
			"Fraction of time the GPU's FP16 pipes were active."),
		c2cTx: activityDesc("c2c_throughput_tx_bytes_per_second",
			"Chip-to-Chip (C2C) traffic transmitted by the GPU in bytes per second."),
		c2cRx: activityDesc("c2c_throughput_rx_bytes_per_second",
			"Chip-to-Chip (C2C) traffic received by the GPU in bytes per second."),
	}
}

// newEnergyDesc builds the energy counter descriptor, nil when the feature is
// disabled.
func newEnergyDesc(prefix string, enabled bool) *prometheus.Desc {
	if !enabled {
		return nil
	}

	return prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "energy_joules_total"),
		"Total energy consumed by the GPU in joules since the driver was last loaded. "+
			"Resets on a driver reload; absent on GPUs that cannot report it.",
		[]string{uuidLabel},
		nil)
}

// newMIGDescs builds the per-MIG-instance descriptors, nil when the feature
// is disabled. Memory belongs to the MIG device (mig_uuid); utilization is
// attributed per GPU instance, which may host several MIG devices.
func newMIGDescs(prefix string, enabled bool) *migDescs {
	if !enabled {
		return nil
	}

	instanceLabels := []string{uuidLabel, gpuInstanceIDLabel}

	memDesc := func(kind string) *prometheus.Desc {
		return prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "mig_memory_"+kind+"_bytes"),
			"Memory of the GPU instance ("+kind+"). The framebuffer belongs to the GPU "+
				"instance and is shared by its compute instances (verified live: sibling "+
				"compute instances report identical values).",
			instanceLabels,
			nil)
	}

	activityDesc := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", name),
			help+" Computed over the window between the two most recent collections, "+
				"absent on the first collection that sees the GPU instance.",
			instanceLabels,
			nil)
	}

	return &migDescs{
		info: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "mig_info"),
			"A metric with a constant '1' value labeled by the identity of a MIG device: "+
				"the parent GPU's uuid, the MIG device's own uuid, its GPU instance and "+
				"compute instance ids, and its profile.",
			[]string{uuidLabel, "mig_uuid", gpuInstanceIDLabel, computeInstanceIDLabel, "profile"},
			nil),
		memTotal:    memDesc("total"),
		memUsed:     memDesc("used"),
		memFree:     memDesc("free"),
		memReserved: memDesc("reserved"),
		graphicsActivity: activityDesc("mig_graphics_activity_ratio",
			"Fraction of time the GPU instance's graphics/compute engines were active."),
		smActivity: activityDesc("mig_sm_activity_ratio",
			"Fraction of time the GPU instance's SMs were active."),
		smOccupancy: activityDesc("mig_sm_occupancy_ratio",
			"Fraction of the GPU instance's resident warp slots that were occupied."),
		tensorActivity: activityDesc("mig_tensor_activity_ratio",
			"Fraction of time the GPU instance's tensor pipes were active."),
		dramBwUtil: activityDesc("mig_dram_bandwidth_utilization_ratio",
			"Fraction of peak memory bandwidth used by the GPU instance."),
		integerActivity: activityDesc("mig_integer_activity_ratio",
			"Fraction of time the GPU instance's integer pipes were active."),
		fp64Activity: activityDesc("mig_fp64_activity_ratio",
			"Fraction of time the GPU instance's FP64 pipes were active."),
		fp32Activity: activityDesc("mig_fp32_activity_ratio",
			"Fraction of time the GPU instance's FP32 pipes were active."),
		fp16Activity: activityDesc("mig_fp16_activity_ratio",
			"Fraction of time the GPU instance's FP16 pipes were active."),
		pcieTx: activityDesc("mig_pcie_throughput_tx_bytes_per_second",
			"PCIe traffic transmitted by the GPU instance."),
		pcieRx: activityDesc("mig_pcie_throughput_rx_bytes_per_second",
			"PCIe traffic received by the GPU instance."),
	}
}

func newFanDescs(prefix string, enabled bool) *fanDescs {
	if !enabled {
		return nil
	}

	fanLabels := []string{uuidLabel, "fan"}

	return &fanDescs{
		currentRatio: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "fan_speed_current_ratio"),
			"Intended operating speed of a GPU fan as a fraction of its maximum speed (0 to 1), "+
				"as reported by the fan controller.",
			fanLabels,
			nil),
		targetRatio: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "fan_speed_target_ratio"),
			"Target speed of a GPU fan as a fraction of its maximum speed (0 to 1).",
			fanLabels,
			nil),
		rpm: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "fan_speed_rpm"),
			"Intended operating speed of a GPU fan in revolutions per minute, "+
				"as reported by the fan controller.",
			fanLabels,
			nil),
		controlPolicy: prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "fan_control_policy"),
			"Control policy of a GPU fan (0 = temperature-controlled automatic, 1 = manual).",
			fanLabels,
			nil),
	}
}

func newBAR1Descs(prefix string, enabled bool) *bar1Descs {
	if !enabled {
		return nil
	}

	bar1Desc := func(kind, help string) *prometheus.Desc {
		return prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "bar1_memory_"+kind+"_bytes"),
			help,
			[]string{uuidLabel},
			nil)
	}

	return &bar1Descs{
		total: bar1Desc("total", "Total BAR1 aperture memory of the GPU in bytes."),
		used:  bar1Desc("used", "Used BAR1 aperture memory of the GPU in bytes."),
		free:  bar1Desc("free", "Free BAR1 aperture memory of the GPU in bytes."),
	}
}

func newTempThresholdDescs(prefix string, enabled bool) *tempThresholdDescs {
	if !enabled {
		return nil
	}

	threshDesc := func(kind, help string) *prometheus.Desc {
		return prometheus.NewDesc(
			prometheus.BuildFQName(prefix, "", "temperature_threshold_"+kind+"_celsius"),
			help,
			[]string{uuidLabel},
			nil)
	}

	return &tempThresholdDescs{
		shutdown:  threshDesc("shutdown", "GPU shutdown temperature threshold in degrees Celsius."),
		slowdown:  threshDesc("slowdown", "GPU hardware slowdown temperature threshold in degrees Celsius."),
		memoryMax: threshDesc("memory_max", "Maximum operating GPU memory temperature threshold in degrees Celsius."),
		gpuMax:    threshDesc("gpu_max", "Maximum operating GPU die temperature threshold in degrees Celsius."),
		acoustic:  threshDesc("acoustic", "Current acoustic temperature target of the GPU in degrees Celsius."),
	}
}

func newPowerSourceDesc(prefix string, enabled bool) *prometheus.Desc {
	if !enabled {
		return nil
	}

	return prometheus.NewDesc(
		prometheus.BuildFQName(prefix, "", "power_source"),
		"Power source feeding the GPU (0 = AC, 1 = battery, 2 = undersized).",
		[]string{uuidLabel},
		nil)
}

// WithContext returns a collector that renders the same metrics but bounds
// its collection by the given context. The HTTP handler uses it to bound each
// scrape's collection by the scrape's own lifetime. The copy shares all
// state with the original; only the context differs, and everything shared is
// immutable after construction or owns its own synchronization.
func (e *GPUExporter) WithContext(ctx context.Context) *GPUExporter {
	scoped := *e
	scoped.ctx = ctx

	return &scoped
}

// SetContext updates the context used by Collect on a collector copy owned
// exclusively by a single in-flight scrape. Callers must not invoke this
// concurrently with Collect.
func (e *GPUExporter) SetContext(ctx context.Context) {
	e.ctx = ctx
}

// Describe describes all the metrics ever exported by the exporter. It
// implements prometheus.Collector.
func (e *GPUExporter) Describe(descCh chan<- *prometheus.Desc) {
	for _, m := range e.qFieldToMetricInfoMap {
		e.sendDesc(descCh, m.desc)
	}

	e.sendDesc(descCh, e.failedScrapesDesc)
	e.sendDesc(descCh, e.exitCodeDesc)
	e.sendDesc(descCh, e.collectSuccessDesc)
	e.sendDesc(descCh, e.collectTimestampDesc)
	e.sendDesc(descCh, e.collectDurationDesc)
	e.sendDesc(descCh, e.gpuInfoDesc)

	for _, desc := range e.computeAppDescs.all() {
		e.sendDesc(descCh, desc)
	}

	for _, desc := range e.graphicsAppDescs.all() {
		e.sendDesc(descCh, desc)
	}

	e.describeExtras(descCh)
}

// Collect fetches the latest reading from the source and delivers it as
// Prometheus metrics. It implements prometheus.Collector.
func (e *GPUExporter) Collect(metricCh chan<- prometheus.Metric) {
	snapshot := e.source.Latest(e.ctx)

	e.renderHealth(metricCh, snapshot)

	// the XID counters render before the no-data return below: a GPU
	// throwing XIDs typically also fails collections, and that is exactly
	// when these series must stay visible
	e.renderXIDs(metricCh)

	if snapshot.Table == nil {
		return
	}

	for _, currentRow := range snapshot.Table.Rows {
		e.renderRow(metricCh, currentRow, snapshot.Extras.CUDAVersion)
	}

	e.renderAppSet(metricCh, e.computeAppDescs, snapshot.Table, snapshot.Apps,
		snapshot.AppsAttempted, snapshot.AppsSuccess)
	e.renderAppSet(metricCh, e.graphicsAppDescs, snapshot.Table, snapshot.GraphicsApps,
		snapshot.GraphicsAppsAttempted, snapshot.GraphicsAppsSuccess)
	e.renderExtras(metricCh, snapshot)
}

func (e *GPUExporter) describeExtras(descCh chan<- *prometheus.Desc) {
	singles := []*prometheus.Desc{
		e.pcieTxDesc, e.pcieRxDesc,
		e.pcieReplaysDesc, e.pcieRolloversDesc,
		e.nvlinkTxDesc, e.nvlinkRxDesc,
		e.energyDesc,
		e.powerSourceDesc,
		e.virtModeDesc,
		e.powerMizerDesc,
		e.slurmJobInfoDesc,
		e.xidCountDesc, e.xidTimestampDesc,
		e.migXIDCountDesc, e.migXIDTimestampDesc,
		e.xidWatcherDesc,
	}

	for _, desc := range singles {
		if desc != nil {
			e.sendDesc(descCh, desc)
		}
	}

	for _, group := range [][]*prometheus.Desc{
		e.nvlinkLinkDescs.all(),
		e.gpmDescs.all(),
		e.migDescs.all(),
		e.fanDescs.all(),
		e.bar1Descs.all(),
		e.tempThresholdDescs.all(),
		e.tlimitThresholdDescs.all(),
		e.pcieErrorDescs.all(),
		e.c2cLinkDescs.all(),
		e.perfPolicyDescs.all(),
		e.repairDescs.all(),
		e.pcieRuntimePMDescs.all(),
		e.vgpuDescs.all(),
	} {
		for _, desc := range group {
			e.sendDesc(descCh, desc)
		}
	}
}

// renderXIDs emits the XID error counters from the dedicated source. Unlike
// every other family they do not come from the snapshot: the counts are
// event-driven, cumulative in-process state served fresh on every scrape.
func (e *GPUExporter) renderXIDs(metricCh chan<- prometheus.Metric) {
	if e.xidCountDesc == nil || e.xids == nil {
		return
	}

	enabled := 0.0
	if e.xids.XIDWatcherEnabled() {
		enabled = 1
	}

	e.sendConst(metricCh, e.xidWatcherDesc, prometheus.GaugeValue, enabled)

	for _, counter := range e.xids.XIDCounts() {
		xid := strconv.FormatUint(counter.XID, 10)

		e.sendLabeledCounter(metricCh, e.xidCountDesc, float64(counter.Count), counter.UUID, xid)
		e.sendLabeledGauge(metricCh, e.xidTimestampDesc,
			float64(counter.LastSeen.UnixNano())/1e9, counter.UUID, xid)
	}

	for _, counter := range e.xids.MIGXIDCounts() {
		xid := strconv.FormatUint(counter.XID, 10)

		e.sendLabeledCounter(metricCh, e.migXIDCountDesc, float64(counter.Count),
			counter.UUID, counter.GPUInstanceID, counter.ComputeInstanceID, xid)
		e.sendLabeledGauge(metricCh, e.migXIDTimestampDesc,
			float64(counter.LastSeen.UnixNano())/1e9,
			counter.UUID, counter.GPUInstanceID, counter.ComputeInstanceID, xid)
	}
}

// sendLabeledCounter emits one constant counter with the given label values,
// logging instead of failing if it cannot be built.
func (e *GPUExporter) sendLabeledCounter(
	metricCh chan<- prometheus.Metric,
	desc *prometheus.Desc,
	value float64,
	labelValues ...string,
) {
	metric, err := prometheus.NewConstMetric(desc, prometheus.CounterValue, value, labelValues...)
	if err != nil {
		e.logger.Error("failed to create metric", "err", err, "desc", desc.String())

		return
	}

	e.sendMetric(metricCh, metric)
}

// renderExtras emits the backend-specific families carried outside the
// query-field schema. A nil descriptor (feature off) or an empty family emits
// nothing: per family, absence is the signal for "could not be read".
//
//nolint:cyclop // flat per-family rendering
func (e *GPUExporter) renderExtras(metricCh chan<- prometheus.Metric, snapshot collect.Snapshot) {
	if e.pcieTxDesc != nil {
		for _, sample := range snapshot.Extras.PCIe {
			e.sendConstWithUUID(metricCh, e.pcieTxDesc, prometheus.GaugeValue,
				sample.TXBytesPerSecond, sample.UUID)
			e.sendConstWithUUID(metricCh, e.pcieRxDesc, prometheus.GaugeValue,
				sample.RXBytesPerSecond, sample.UUID)
		}
	}

	if e.pcieReplaysDesc != nil {
		for _, sample := range snapshot.Extras.PCIeReplays {
			if sample.Replays != nil {
				e.sendConstWithUUID(metricCh, e.pcieReplaysDesc, prometheus.CounterValue,
					float64(*sample.Replays), sample.UUID)
			}

			if sample.Rollovers != nil {
				e.sendConstWithUUID(metricCh, e.pcieRolloversDesc, prometheus.CounterValue,
					float64(*sample.Rollovers), sample.UUID)
			}
		}
	}

	e.renderNVLinkExtras(metricCh, snapshot.Extras.NVLink)

	if e.gpmDescs != nil {
		for _, util := range snapshot.Extras.GPM {
			e.renderGPUUtilization(metricCh, util)
		}
	}

	if e.energyDesc != nil {
		for _, counter := range snapshot.Extras.Energy {
			e.sendConstWithUUID(metricCh, e.energyDesc, prometheus.CounterValue,
				counter.Joules, counter.UUID)
		}
	}

	if e.migDescs != nil {
		// utilization is per GPU instance while the entries are per MIG
		// device (compute instance): emit each GPU instance's series once
		emittedGIs := map[string]bool{}

		for _, instance := range snapshot.Extras.MIG {
			e.renderMIGInstance(metricCh, instance, emittedGIs)
		}
	}

	e.renderHardwareExtras(metricCh, snapshot.Extras)
	e.renderExtendedExtras(metricCh, snapshot.Extras)
	e.renderVGPUExtras(metricCh, snapshot.Extras)

	if e.slurmJobInfoDesc != nil {
		for _, job := range snapshot.Extras.SlurmJobs {
			e.sendLabeledGauge(metricCh, e.slurmJobInfoDesc, 1,
				job.UUID, job.GPUInstanceID, job.ComputeInstanceID,
				job.JobID, job.JobUser, job.JobPartition)
		}
	}
}

func (e *GPUExporter) renderHardwareExtras(metricCh chan<- prometheus.Metric, extras collect.Extras) {
	e.renderFanExtras(metricCh, extras.Fans)

	if e.bar1Descs != nil {
		for _, mem := range extras.BAR1 {
			e.sendConstWithUUID(metricCh, e.bar1Descs.total, prometheus.GaugeValue, float64(mem.Total), mem.UUID)
			e.sendConstWithUUID(metricCh, e.bar1Descs.used, prometheus.GaugeValue, float64(mem.Used), mem.UUID)
			e.sendConstWithUUID(metricCh, e.bar1Descs.free, prometheus.GaugeValue, float64(mem.Free), mem.UUID)
		}
	}

	if e.tempThresholdDescs != nil {
		for _, thresh := range extras.TemperatureThresholds {
			for _, entry := range []struct {
				desc  *prometheus.Desc
				value *uint32
			}{
				{e.tempThresholdDescs.shutdown, thresh.Shutdown},
				{e.tempThresholdDescs.slowdown, thresh.Slowdown},
				{e.tempThresholdDescs.memoryMax, thresh.MemoryMax},
				{e.tempThresholdDescs.gpuMax, thresh.GPUMax},
				{e.tempThresholdDescs.acoustic, thresh.Acoustic},
			} {
				if entry.value != nil {
					e.sendConstWithUUID(metricCh, entry.desc, prometheus.GaugeValue, float64(*entry.value), thresh.UUID)
				}
			}
		}
	}

	if e.powerSourceDesc != nil {
		for _, src := range extras.PowerSources {
			e.sendConstWithUUID(metricCh, e.powerSourceDesc, prometheus.GaugeValue, float64(src.Source), src.UUID)
		}
	}
}

func (e *GPUExporter) renderGPUUtilization(metricCh chan<- prometheus.Metric, util collect.GPUUtilization) {
	for _, entry := range []struct {
		desc  *prometheus.Desc
		value *float64
	}{
		{e.gpmDescs.graphicsActivity, util.GraphicsActivityRatio},
		{e.gpmDescs.smActivity, util.SMActivityRatio},
		{e.gpmDescs.smOccupancy, util.SMOccupancyRatio},
		{e.gpmDescs.tensorActivity, util.TensorActivityRatio},
		{e.gpmDescs.dramBwUtil, util.DRAMBandwidthUtilizationRatio},
		{e.gpmDescs.integerActivity, util.IntegerActivityRatio},
		{e.gpmDescs.fp64Activity, util.FP64ActivityRatio},
		{e.gpmDescs.fp32Activity, util.FP32ActivityRatio},
		{e.gpmDescs.fp16Activity, util.FP16ActivityRatio},
		{e.gpmDescs.c2cTx, util.C2CTXBytesPerSecond},
		{e.gpmDescs.c2cRx, util.C2CRXBytesPerSecond},
	} {
		if entry.value == nil {
			continue
		}

		e.sendConstWithUUID(metricCh, entry.desc, prometheus.GaugeValue, *entry.value, util.UUID)
	}
}

// renderMIGInstance emits one MIG device's info series, plus its GPU
// instance's memory and utilization when the GPU instance was not rendered
// yet this scrape: memory and activity belong to the GPU instance (its
// compute instances share both), so one series per GPU instance.
func (e *GPUExporter) renderMIGInstance(
	metricCh chan<- prometheus.Metric,
	instance collect.MIGInstance,
	emittedGIs map[string]bool,
) {
	e.sendLabeledGauge(metricCh, e.migDescs.info, 1,
		instance.ParentUUID, instance.UUID, instance.GPUInstanceID, instance.ComputeInstanceID, instance.Profile)

	giKey := instance.ParentUUID + "/" + instance.GPUInstanceID
	if emittedGIs[giKey] {
		return
	}

	emittedGIs[giKey] = true

	instanceLabels := []string{instance.ParentUUID, instance.GPUInstanceID}

	if memory := instance.Memory; memory != nil {
		e.sendLabeledGauge(metricCh, e.migDescs.memTotal, float64(memory.Total), instanceLabels...)
		e.sendLabeledGauge(metricCh, e.migDescs.memUsed, float64(memory.Used), instanceLabels...)
		e.sendLabeledGauge(metricCh, e.migDescs.memFree, float64(memory.Free), instanceLabels...)

		if memory.Reserved != nil {
			e.sendLabeledGauge(metricCh, e.migDescs.memReserved, float64(*memory.Reserved), instanceLabels...)
		}
	}

	util := instance.Utilization
	if util == nil {
		return
	}

	for _, entry := range []struct {
		desc  *prometheus.Desc
		value *float64
	}{
		{e.migDescs.graphicsActivity, util.GraphicsActivityRatio},
		{e.migDescs.smActivity, util.SMActivityRatio},
		{e.migDescs.smOccupancy, util.SMOccupancyRatio},
		{e.migDescs.tensorActivity, util.TensorActivityRatio},
		{e.migDescs.dramBwUtil, util.DRAMBandwidthUtilizationRatio},
		{e.migDescs.integerActivity, util.IntegerActivityRatio},
		{e.migDescs.fp64Activity, util.FP64ActivityRatio},
		{e.migDescs.fp32Activity, util.FP32ActivityRatio},
		{e.migDescs.fp16Activity, util.FP16ActivityRatio},
		{e.migDescs.pcieTx, util.PCIeTXBytesPerSecond},
		{e.migDescs.pcieRx, util.PCIeRXBytesPerSecond},
	} {
		if entry.value == nil {
			continue
		}

		e.sendLabeledGauge(metricCh, entry.desc, *entry.value, instanceLabels...)
	}
}

// sendLabeledGauge emits one constant gauge with the given label values,
// logging instead of failing if it cannot be built.
func (e *GPUExporter) sendLabeledGauge(
	metricCh chan<- prometheus.Metric,
	desc *prometheus.Desc,
	value float64,
	labelValues ...string,
) {
	metric, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, value, labelValues...)
	if err != nil {
		e.logger.Error("failed to create metric", "err", err, "desc", desc.String())

		return
	}

	e.sendMetric(metricCh, metric)
}

// sendConstWithUUID emits one constant metric carrying the uuid label,
// logging instead of failing if it cannot be built.
func (e *GPUExporter) sendConstWithUUID(
	metricCh chan<- prometheus.Metric,
	desc *prometheus.Desc,
	valueType prometheus.ValueType,
	value float64,
	uuid string,
) {
	metric, err := prometheus.NewConstMetric(desc, valueType, value, uuid)
	if err != nil {
		e.logger.Error("failed to create metric", "err", err, "desc", desc.String(), "uuid", uuid)

		return
	}

	e.sendMetric(metricCh, metric)
}

// renderAppSet emits one per-process metric family (compute or graphics).
// Failure must not look like idle: when the per-process query failed, only the
// success gauge (0) is emitted and every per-process series is suppressed,
// including the zero-filled per-GPU count, so "no processes" (count 0, success
// 1) stays distinguishable from "could not observe the process list" (no count
// series, success 0).
func (e *GPUExporter) renderAppSet(
	metricCh chan<- prometheus.Metric,
	descs *appDescs,
	table *nvidiasmi.Table,
	apps []nvidiasmi.ComputeApp,
	attempted bool,
	succeeded bool,
) {
	if descs == nil || !attempted {
		return
	}

	success := 0.0
	if succeeded {
		success = 1
	}

	e.sendConst(metricCh, descs.success, prometheus.GaugeValue, success)

	if !succeeded {
		return
	}

	// zero-fill the per-GPU count from the GPU table, so an idle GPU reports
	// an explicit 0 instead of a missing series
	counts := make(map[string]float64, len(table.Rows))
	for _, row := range table.Rows {
		counts[nvidiasmi.NormalizeUUID(row.QFieldToCells[nvidiasmi.UUIDQField].RawValue)] = 0
	}

	for _, app := range apps {
		counts[app.GPUUUID]++

		e.renderApp(metricCh, descs, app)
	}

	for uuid, count := range counts {
		metric, err := prometheus.NewConstMetric(descs.count, prometheus.GaugeValue, count, uuid)
		if err != nil {
			e.logger.Error("failed to create per-process count metric", "err", err, "uuid", uuid)

			continue
		}

		e.sendMetric(metricCh, metric)
	}
}

// renderApp emits the info, utilization, and memory metrics for a single process.
func (e *GPUExporter) renderApp(metricCh chan<- prometheus.Metric, descs *appDescs, app nvidiasmi.ComputeApp) {
	e.sendAppMetric(metricCh, descs.info, 1, app)

	if util := app.Utilization; util != nil {
		e.sendOptionalAppMetric(metricCh, descs.smUtil, util.SMRatio, app)
		e.sendOptionalAppMetric(metricCh, descs.memoryUtil, util.MemoryRatio, app)
		e.sendOptionalAppMetric(metricCh, descs.encoderUtil, util.EncoderRatio, app)
		e.sendOptionalAppMetric(metricCh, descs.decoderUtil, util.DecoderRatio, app)
		e.sendOptionalAppMetric(metricCh, descs.jpegUtil, util.JPEGRatio, app)
		e.sendOptionalAppMetric(metricCh, descs.ofaUtil, util.OFARatio, app)
	}

	if nvidiasmi.IsKnownAbsentValue(app.UsedMemory) {
		// an expected state ("[N/A]" on Windows WDDM, "[Insufficient
		// Permissions]" in restricted containers), reported for every
		// process on every collection: skip without logging
		return
	}

	num, err := nvidiasmi.TransformRawValue(app.UsedMemory, nvidiasmi.UsedMemoryMultiplier)
	if err != nil {
		if e.logger.Enabled(e.ctx, slog.LevelDebug) {
			e.logger.Debug("failed to transform per-process memory value",
				"err", err, "raw_value", app.UsedMemory, "pid", app.PID)
		}

		return
	}

	e.sendAppMetric(metricCh, descs.memory, num, app)
}

// sendOptionalAppMetric emits one per-process gauge when value is non-nil.
func (e *GPUExporter) sendOptionalAppMetric(
	metricCh chan<- prometheus.Metric,
	desc *prometheus.Desc,
	value *float64,
	app nvidiasmi.ComputeApp,
) {
	if value == nil {
		return
	}

	e.sendAppMetric(metricCh, desc, *value, app)
}

// sendAppMetric emits one per-process gauge carrying the compute app labels.
func (e *GPUExporter) sendAppMetric(
	metricCh chan<- prometheus.Metric,
	desc *prometheus.Desc,
	value float64,
	app nvidiasmi.ComputeApp,
) {
	labelValues := []string{app.GPUUUID, app.PID, app.ProcessName}
	if e.appMIGLabels {
		labelValues = append(labelValues, app.GPUInstanceID, app.ComputeInstanceID)
	}

	if e.appIdentityLabels {
		labelValues = append(labelValues, app.ContainerID, app.SystemdUnit)
	}

	metric, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, value, labelValues...)
	if err != nil {
		e.logger.Error("failed to create per-process metric", "err", err, "pid", app.PID)

		return
	}

	e.sendMetric(metricCh, metric)
}

// renderHealth emits the collection health metrics from the snapshot's
// explicit state. The failure counter and the success gauge are always
// emitted (the gauge reads 0 before the first attempt); the exit code and
// duration are omitted until a first collection completes, and the success
// timestamp until a first success, rather than reporting meaningless zeros.
func (e *GPUExporter) renderHealth(metricCh chan<- prometheus.Metric, snapshot collect.Snapshot) {
	e.sendConst(metricCh, e.failedScrapesDesc, prometheus.CounterValue, float64(snapshot.Failures))

	success := 0.0
	if snapshot.Success {
		success = 1
	}

	e.sendConst(metricCh, e.collectSuccessDesc, prometheus.GaugeValue, success)

	if snapshot.Attempted {
		e.sendConst(metricCh, e.exitCodeDesc, prometheus.GaugeValue, float64(snapshot.ExitCode))
		e.sendConst(metricCh, e.collectDurationDesc, prometheus.GaugeValue, snapshot.Duration.Seconds())
	}

	if !snapshot.LastSuccess.IsZero() {
		e.sendConst(metricCh, e.collectTimestampDesc, prometheus.GaugeValue,
			float64(snapshot.LastSuccess.UnixNano())/1e9)
	}
}

// sendConst emits one constant metric, logging instead of failing if it cannot
// be built.
func (e *GPUExporter) sendConst(
	metricCh chan<- prometheus.Metric,
	desc *prometheus.Desc,
	valueType prometheus.ValueType,
	value float64,
) {
	metric, err := prometheus.NewConstMetric(desc, valueType, value)
	if err != nil {
		e.logger.Error("failed to create metric", "err", err, "desc", desc.String())

		return
	}

	e.sendMetric(metricCh, metric)
}

// renderRow emits the gpu_info metric and one metric per queried field for a
// single GPU row. cudaVersion fills the appended cuda_version label, which
// comes from the collection's extras rather than the row's cells.
func (e *GPUExporter) renderRow(metricCh chan<- prometheus.Metric, row nvidiasmi.Row, cudaVersion string) {
	uuid := nvidiasmi.NormalizeUUID(row.QFieldToCells[nvidiasmi.UUIDQField].RawValue)

	labelValues := make([]string, len(e.fields.Info)+1)

	for idx, infoField := range e.fields.Info {
		if infoField.QField == nvidiasmi.UUIDQField {
			labelValues[idx] = uuid

			continue
		}

		labelValues[idx] = row.QFieldToCells[infoField.QField].RawValue
	}

	labelValues[len(e.fields.Info)] = cudaVersion

	infoMetric, infoMetricErr := prometheus.NewConstMetric(e.gpuInfoDesc, prometheus.GaugeValue,
		1, labelValues...)
	if infoMetricErr != nil {
		e.logger.Error("failed to create info metric", "err", infoMetricErr)

		return
	}

	e.sendMetric(metricCh, infoMetric)

	for _, currentCell := range row.Cells {
		e.renderCell(metricCh, currentCell, uuid)
	}
}

// renderCell emits one query field's metric for one GPU. A cell no descriptor
// was built for is skipped: BuildQFieldToMetricInfoMap reported it once at
// startup, and there is nothing to emit it under.
func (e *GPUExporter) renderCell(metricCh chan<- prometheus.Metric, cell nvidiasmi.Cell, uuid string) {
	metricInfo, described := e.qFieldToMetricInfoMap[cell.QField]
	if !described {
		return
	}

	num, numErr := nvidiasmi.TransformFieldValue(cell.QField, cell.RawValue, metricInfo.ValueMultiplier)
	if numErr != nil {
		switch {
		case errors.Is(numErr, nvidiasmi.ErrAbsentValue):
			// expected unavailable reading (e.g. an unsupported field), skip quietly
		case nvidiasmi.IsEnumMappedField(cell.QField):
			// an enum field returned a value we do not map: never guess a number,
			// but surface it so a new/unexpected state is not silently invisible
			e.logger.Warn("skipping metric: unrecognized enum value", "query_field_name",
				cell.QField, "raw_value", cell.RawValue)
		default:
			if e.logger.Enabled(e.ctx, slog.LevelDebug) {
				e.logger.Debug("failed to transform raw value", "err", numErr, "query_field_name",
					cell.QField, "raw_value", cell.RawValue)
			}
		}

		return
	}

	metric, metricErr := prometheus.NewConstMetric(metricInfo.desc, metricInfo.MType, num, uuid)
	if metricErr != nil {
		e.logger.Error("failed to create metric", "err", metricErr, "query_field_name",
			cell.QField, "raw_value", cell.RawValue)

		return
	}

	e.sendMetric(metricCh, metric)
}

// sendMetric delivers unconditionally: the Prometheus registry drains the
// channel until Collect returns, and delivery must not depend on the process
// context. With shutdown-on-error, the fatal collection cancels that context
// before rendering, and the final scrape still has to carry the health
// metrics that explain the shutdown.
func (e *GPUExporter) sendMetric(metricCh chan<- prometheus.Metric, metric prometheus.Metric) {
	metricCh <- metric
}

func (e *GPUExporter) sendDesc(descCh chan<- *prometheus.Desc, desc *prometheus.Desc) {
	descCh <- desc
}

type MetricInfo struct {
	desc            *prometheus.Desc
	MType           prometheus.ValueType
	ValueMultiplier float64
}

// fixedMetricNames are the metric names the exporter owns outside the query
// field schema, without the prefix. They are listed rather than derived because
// they are built across several constructors; TestReservedMetricNamesCoverAll
// pins the list against what the exporter actually describes, so a new family
// cannot be added without appearing here.
var fixedMetricNames = []string{
	// health
	"failed_scrapes_total", "last_collect_success",
	"last_collect_success_timestamp_seconds", "last_collect_duration_seconds",
	// identity
	"gpu_info",
	// per-process
	"compute_app_info", "compute_app_used_memory_bytes",
	"compute_app_sm_utilization_ratio", "compute_app_memory_utilization_ratio",
	"compute_app_encoder_utilization_ratio", "compute_app_decoder_utilization_ratio",
	"compute_app_jpeg_utilization_ratio", "compute_app_ofa_utilization_ratio",
	"compute_apps", "compute_apps_last_collect_success",
	"graphics_app_info", "graphics_app_used_memory_bytes",
	"graphics_app_sm_utilization_ratio", "graphics_app_memory_utilization_ratio",
	"graphics_app_encoder_utilization_ratio", "graphics_app_decoder_utilization_ratio",
	"graphics_app_jpeg_utilization_ratio", "graphics_app_ofa_utilization_ratio",
	"graphics_apps", "graphics_apps_last_collect_success",
	// nvml extras
	"pcie_throughput_tx_bytes_per_second", "pcie_throughput_rx_bytes_per_second",
	"pcie_replays_total", "pcie_replay_rollovers_total",
	"pcie_errors_total", "pcie_l0_to_recovery_total",
	"nvlink_tx_bytes_total", "nvlink_rx_bytes_total",
	"nvlink_links", "nvlink_active_links",
	"nvlink_recovery_events_total", "nvlink_recovery_failed_events_total",
	"c2c_links", "c2c_active_links",
	"perf_policy_violation_seconds_total", "perf_policy_base_clocks_violation_seconds_total",
	"graphics_activity_ratio", "sm_activity_ratio", "sm_occupancy_ratio",
	"tensor_activity_ratio", "dram_bandwidth_utilization_ratio",
	"integer_activity_ratio", "fp64_activity_ratio", "fp32_activity_ratio", "fp16_activity_ratio",
	"c2c_throughput_tx_bytes_per_second", "c2c_throughput_rx_bytes_per_second",
	"energy_joules_total",
	"mig_info", "mig_memory_total_bytes", "mig_memory_used_bytes",
	"mig_memory_free_bytes", "mig_memory_reserved_bytes",
	"mig_graphics_activity_ratio", "mig_sm_activity_ratio", "mig_sm_occupancy_ratio",
	"mig_tensor_activity_ratio", "mig_dram_bandwidth_utilization_ratio",
	"mig_integer_activity_ratio", "mig_fp64_activity_ratio", "mig_fp32_activity_ratio", "mig_fp16_activity_ratio",
	"mig_pcie_throughput_tx_bytes_per_second", "mig_pcie_throughput_rx_bytes_per_second",
	"fan_speed_current_ratio", "fan_speed_target_ratio", "fan_speed_rpm", "fan_control_policy",
	"bar1_memory_total_bytes", "bar1_memory_used_bytes", "bar1_memory_free_bytes",
	"temperature_threshold_shutdown_celsius", "temperature_threshold_slowdown_celsius",
	"temperature_threshold_memory_max_celsius", "temperature_threshold_gpu_max_celsius",
	"temperature_threshold_acoustic_celsius",
	"temperature_tlimit_threshold_shutdown_celsius", "temperature_tlimit_threshold_slowdown_celsius",
	"temperature_tlimit_threshold_memory_max_celsius", "temperature_tlimit_threshold_gpu_max_celsius",
	"power_source",
	"repair_pending", "unrepairable_memory",
	"virtualization_mode", "power_mizer_mode",
	"pcie_runtime_suspended_seconds_total", "pcie_runtime_active_seconds_total",
	"vgpu_info",
	"vgpu_memory_total_bytes", "vgpu_memory_used_bytes",
	"vgpu_licensed",
	"vgpu_utilization_gpu_ratio", "vgpu_utilization_memory_ratio",
	"vgpu_utilization_encoder_ratio", "vgpu_utilization_decoder_ratio",
	"vgpu_utilization_jpeg_ratio", "vgpu_utilization_ofa_ratio",
	"vgpu_instances",
	// XID
	"xid_errors_total", "xid_last_timestamp_seconds",
	"mig_xid_errors_total", "mig_xid_last_timestamp_seconds",
	"xid_watcher_enabled",
	// Slurm
	"slurm_job_info",
}

// reservedMetricNames returns the fully-qualified names no query field may
// claim. Every family is reserved regardless of whether its feature is on, so
// enabling one later cannot turn a working configuration into a failing one.
func reservedMetricNames(prefix string, exitCodeMetric ExitCodeMetric) map[string]struct{} {
	names := make(map[string]struct{}, len(fixedMetricNames)+2)

	for _, name := range fixedMetricNames {
		names[prometheus.BuildFQName(prefix, "", name)] = struct{}{}
	}

	// both backends' collection status names, so switching backend cannot
	// newly collide either
	for _, metric := range []ExitCodeMetric{ExecExitCodeMetric, NVMLReturnCodeMetric, exitCodeMetric} {
		names[prometheus.BuildFQName(prefix, "", metric.Name)] = struct{}{}
	}

	return names
}

// BuildQFieldToMetricInfoMap builds the per-field metric descriptors. A field
// whose returned name yields no usable metric name, one another field already
// claimed, or one reserved by a family the exporter owns, is left out: the whole
// exporter is registered as one collector, so a single unusable or conflicting
// descriptor would fail registration wholesale instead of costing one series.
func BuildQFieldToMetricInfoMap(
	prefix string,
	qFieldtoRFieldMap map[nvidiasmi.QField]nvidiasmi.RField,
	reserved map[string]struct{},
	logger *slog.Logger,
) map[nvidiasmi.QField]MetricInfo {
	// Sorted, so the outcome never depends on map iteration order.
	qFields := slices.Sorted(maps.Keys(qFieldtoRFieldMap))

	// derived once per field, so the guards below and the descriptor can never
	// disagree about the name
	type derived struct {
		fqName     string
		multiplier float64
	}

	names := make(map[nvidiasmi.QField]derived, len(qFields))
	claimants := make(map[string][]nvidiasmi.QField, len(qFields))

	for _, qField := range qFields {
		fqName, multiplier := BuildFQNameAndMultiplier(prefix, qFieldtoRFieldMap[qField], logger)
		names[qField] = derived{fqName: fqName, multiplier: multiplier}
		claimants[fqName] = append(claimants[fqName], qField)
	}

	result := make(map[nvidiasmi.QField]MetricInfo, len(qFields))

	for _, qField := range qFields {
		rField := qFieldtoRFieldMap[qField]

		fqName := names[qField].fqName
		if fqName == "" {
			logger.Error("skipping metric: returned field yields no metric name",
				"query_field_name", qField, "rfield_name", rField)

			continue
		}

		if _, isReserved := reserved[fqName]; isReserved {
			logger.Error("skipping metric: returned field maps to a metric name the exporter owns, "+
				"please report it in the project's issue tracker",
				"metric_name", fqName, "query_field_name", qField, "rfield_name", rField)

			continue
		}

		// Every claimant of a contested name is dropped, not just the losers.
		// Which query field "owns" a derived name is not something this can
		// know, and publishing one field's reading under a name another field
		// also claims would put a wrong value on an established series. An
		// absent metric is a visible gap; a plausible wrong one is not.
		if others := claimants[fqName]; len(others) > 1 {
			logger.Error("skipping metric: several returned fields map to the same metric name, "+
				"please report it in the project's issue tracker",
				"metric_name", fqName, "query_field_names", others)

			continue
		}

		result[qField] = MetricInfo{
			desc:            prometheus.NewDesc(fqName, string(rField), []string{uuidLabel}, nil),
			MType:           prometheus.GaugeValue,
			ValueMultiplier: names[qField].multiplier,
		}
	}

	return result
}

func BuildMetricInfo(prefix string, rField nvidiasmi.RField, logger *slog.Logger) MetricInfo {
	fqName, multiplier := BuildFQNameAndMultiplier(prefix, rField, logger)
	desc := prometheus.NewDesc(fqName, string(rField), []string{uuidLabel}, nil)

	return MetricInfo{
		desc:            desc,
		MType:           prometheus.GaugeValue,
		ValueMultiplier: multiplier,
	}
}

func BuildFQNameAndMultiplier(
	prefix string,
	rField nvidiasmi.RField,
	logger *slog.Logger,
) (string, float64) {
	rFieldStr := string(rField)
	suffixTransformed := rFieldStr
	multiplier := 1.0
	split, _, _ := strings.Cut(rFieldStr, " ")

	for _, unit := range knownUnitSuffixes {
		if strings.HasSuffix(rFieldStr, unit.suffix) {
			suffixTransformed = split + unit.nameSuffix
			multiplier = unit.multiplier

			break
		}
	}

	suffixTransformed = strings.ReplaceAll(suffixTransformed, ".", "_")
	suffixTransformed = util.ToSnakeCase(suffixTransformed)

	// an unrecognized unit means a best-effort name that a future release
	// may replace with a proper mapping, so it warns even when the
	// best-effort spelling happens to be legal
	bestEffort := strings.ContainsAny(suffixTransformed, " []")

	suffixTransformed = strings.ReplaceAll(suffixTransformed, " [", "_")
	suffixTransformed = strings.ReplaceAll(suffixTransformed, "]", "")

	if invalidNameCharRuns.MatchString(suffixTransformed) {
		// an unrecognized unit or field name can carry characters that are
		// not legal in a metric name (e.g. the "/" of a rate). left in, the
		// exposed spelling would depend on the scraper's name-escaping
		// negotiation, so normalize here and keep one stable name instead
		suffixTransformed = invalidNameCharRuns.ReplaceAllString(suffixTransformed, "_")
		bestEffort = true
	}

	if bestEffort {
		logger.Error("returned field contains unexpected characters, "+
			"it is parsed it with best effort, but it might get renamed in the future. "+
			"please report it in the project's issue tracker",
			"rfield_name", rFieldStr,
			"parsed_name", suffixTransformed,
		)
	}

	fqName := prometheus.BuildFQName(prefix, "", suffixTransformed)

	return fqName, multiplier
}
