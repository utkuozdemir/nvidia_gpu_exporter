package nvmlnative

// symbolRequirement declares the exported driver-library symbols one Go call
// site can be served by: any one of the alternatives suffices, which covers
// NVML's versioned entry points. The drift test checks these against the
// nvml-symbols inventory recorded in the captures; a companion test parses
// the collector source so a new call site cannot be added without an entry
// here.
type symbolRequirement struct {
	goCall string
	anyOf  []string
	serves string
}

//nolint:gochecknoglobals,goconst // shared requirement manifest; field names repeat by design
var nvmlSymbolRequirements = []symbolRequirement{
	{
		// the guarded surface collapses the handler indirection: the adapter
		// calls GetC2cModeInfoV().V1(), collector code calls this.
		goCall: "GetC2cModeInfoV1",
		anyOf:  []string{"nvmlDeviceGetC2cModeInfoV"},
		serves: "c2c.mode",
	},
	{
		// as above, for the fabric handler's V2.
		goCall: "GetGpuFabricInfoV2",
		anyOf:  []string{"nvmlDeviceGetGpuFabricInfoV"},
		serves: "fabric.*",
	},
	{goCall: "init", anyOf: []string{"nvmlInit_v2", "nvmlInit"}, serves: "NVML initialization"},
	{goCall: "shutdown", anyOf: []string{"nvmlShutdown"}, serves: "NVML shutdown"},
	{
		goCall: "deviceCount",
		anyOf:  []string{"nvmlDeviceGetCount_v2", "nvmlDeviceGetCount"},
		serves: "device enumeration",
	},
	{
		goCall: "deviceByIndex",
		anyOf:  []string{"nvmlDeviceGetHandleByIndex_v2", "nvmlDeviceGetHandleByIndex"},
		serves: "device enumeration",
	},
	{goCall: "driverVersion", anyOf: []string{"nvmlSystemGetDriverVersion"}, serves: "driver_version"},
	{
		goCall: "cudaDriverVersion",
		anyOf:  []string{"nvmlSystemGetCudaDriverVersion"},
		serves: "gpu_info cuda_version label",
	},
	{goCall: "processName", anyOf: []string{"nvmlSystemGetProcessName"}, serves: "per-process metrics"},
	{
		goCall: "GetTotalEnergyConsumption",
		anyOf:  []string{"nvmlDeviceGetTotalEnergyConsumption"},
		serves: "energy_joules_total",
	},
	{
		goCall: "GetMaxMigDeviceCount",
		anyOf:  []string{"nvmlDeviceGetMaxMigDeviceCount"},
		serves: "mig_* metrics",
	},
	{
		goCall: "GetMigDeviceHandleByIndex",
		anyOf:  []string{"nvmlDeviceGetMigDeviceHandleByIndex"},
		serves: "mig_* metrics",
	},
	{
		goCall: "GetGpuInstanceId",
		anyOf:  []string{"nvmlDeviceGetGpuInstanceId"},
		serves: "mig_* metrics, per-process MIG attribution",
	},
	{
		goCall: "GetComputeInstanceId",
		anyOf:  []string{"nvmlDeviceGetComputeInstanceId"},
		serves: "mig_* metrics, per-process MIG attribution",
	},
	{
		goCall: "GpmQueryDeviceSupport",
		anyOf:  []string{"nvmlGpmQueryDeviceSupport"},
		serves: "mig_*_ratio, mig_pcie_throughput_*",
	},
	{
		goCall: "gpmSampleAlloc",
		anyOf:  []string{"nvmlGpmSampleAlloc"},
		serves: "mig_*_ratio, mig_pcie_throughput_*",
	},
	{
		goCall: "gpmSampleFree",
		anyOf:  []string{"nvmlGpmSampleFree"},
		serves: "mig_*_ratio, mig_pcie_throughput_*",
	},
	{
		goCall: "gpmSampleGet",
		anyOf:  []string{"nvmlGpmSampleGet"},
		serves: "graphics/sm/tensor_activity_ratio, sm_occupancy_ratio, dram_bandwidth_utilization_ratio",
	},
	{
		goCall: "gpmMigSampleGet",
		anyOf:  []string{"nvmlGpmMigSampleGet"},
		serves: "mig_*_ratio, mig_pcie_throughput_*",
	},
	{
		goCall: "gpmMetricsGet",
		anyOf:  []string{"nvmlGpmMetricsGet"},
		serves: "mig_*_ratio, mig_pcie_throughput_*",
	},
	{
		goCall: "eventSetCreate",
		anyOf:  []string{"nvmlEventSetCreate"},
		serves: "xid_errors_total",
	},
	{
		goCall: "RegisterEvents",
		anyOf:  []string{"nvmlDeviceRegisterEvents"},
		serves: "xid_errors_total",
	},
	{
		// reached as interface methods on the event set (not scannable call
		// shapes); listed so the inventory check still proves the driver
		// carries them
		goCall: "eventSetWait",
		anyOf:  []string{"nvmlEventSetWait_v2", "nvmlEventSetWait"},
		serves: "xid_errors_total",
	},
	{
		goCall: "eventSetFree",
		anyOf:  []string{"nvmlEventSetFree"},
		serves: "xid_errors_total",
	},
	{
		// the unversioned symbol is accepted as an alternative because the
		// 590 driver library genuinely ships no v2 export (verified live on
		// an H200: the recorded capture inventory of 405 symbols matches
		// the library exactly). The call site probes the export first and
		// leaves the inactive fields absent when it is missing, so the
		// requirement the inventory must prove is only the classic call.
		goCall: "GetRemappedRows_v2",
		anyOf:  []string{"nvmlDeviceGetRemappedRows_v2", "nvmlDeviceGetRemappedRows"},
		serves: "remapped_rows.*_inactive",
	},
	{
		goCall: "GetPcieThroughput",
		anyOf:  []string{"nvmlDeviceGetPcieThroughput"},
		serves: "pcie_throughput_*_bytes_per_second",
	},
	{goCall: "validateInforom", anyOf: []string{"nvmlDeviceValidateInforom"}, serves: "inforom.checksum_validation"},
	{goCall: "deviceGetGpuUptimeV1", anyOf: []string{"nvmlDeviceGetGpuUptime_v1"}, serves: "gpu_uptime"},
	{goCall: "deviceGetTemperatureV", anyOf: []string{"nvmlDeviceGetTemperatureV"}, serves: "temperature.gpu_max"},
	{goCall: "deviceGetFanSpeedRPM", anyOf: []string{"nvmlDeviceGetFanSpeedRPM"}, serves: "fan_speed_rpm"},
	{
		goCall: "deviceGetProcessesUtilizationInfo",
		anyOf:  []string{"nvmlDeviceGetProcessesUtilizationInfo"},
		serves: "per-process utilization metrics (including jpeg and ofa)",
	},
	{goCall: "GetNumFans", anyOf: []string{"nvmlDeviceGetNumFans"}, serves: "fan_speed_*"},
	{goCall: "GetFanSpeed_v2", anyOf: []string{"nvmlDeviceGetFanSpeed_v2"}, serves: "fan_speed_current_ratio"},
	{goCall: "GetTargetFanSpeed", anyOf: []string{"nvmlDeviceGetTargetFanSpeed"}, serves: "fan_speed_target_ratio"},
	{goCall: "GetBAR1MemoryInfo", anyOf: []string{"nvmlDeviceGetBAR1MemoryInfo"}, serves: "bar1_memory_*_bytes"},
	{
		goCall: "GetTemperatureThreshold",
		anyOf:  []string{"nvmlDeviceGetTemperatureThreshold"},
		serves: "temperature_threshold_*_celsius",
	},
	{goCall: "GetPowerSource", anyOf: []string{"nvmlDeviceGetPowerSource"}, serves: "power_source"},
	{
		goCall: "GetBBXTimeData_v1",
		anyOf:  []string{"nvmlDeviceGetBBXTimeData_v1"},
		serves: "bbx.time_run",
	},
	{
		goCall: "GetName",
		anyOf:  []string{"nvmlDeviceGetName", "nvmlDeviceGetName_v2", "nvmlDeviceGetName_v3"},
		serves: "name",
	},
	{
		goCall: "GetSerial",
		anyOf:  []string{"nvmlDeviceGetSerial", "nvmlDeviceGetSerial_v2", "nvmlDeviceGetSerial_v3"},
		serves: "serial",
	},
	{
		goCall: "GetUUID",
		anyOf:  []string{"nvmlDeviceGetUUID", "nvmlDeviceGetUUID_v2", "nvmlDeviceGetUUID_v3"},
		serves: "uuid",
	},
	{
		goCall: "GetIndex",
		anyOf:  []string{"nvmlDeviceGetIndex", "nvmlDeviceGetIndex_v2", "nvmlDeviceGetIndex_v3"},
		serves: "index",
	},
	{
		goCall: "GetPciInfo",
		anyOf:  []string{"nvmlDeviceGetPciInfo", "nvmlDeviceGetPciInfo_v2", "nvmlDeviceGetPciInfo_v3"},
		serves: "pci.bus_id, pci.domain, pci.bus, pci.device, pci.device_id, pci.sub_device_id",
	},
	{
		goCall: "GetPciInfoExt",
		anyOf:  []string{"nvmlDeviceGetPciInfoExt", "nvmlDeviceGetPciInfoExt_v2", "nvmlDeviceGetPciInfoExt_v3"},
		serves: "pci.baseClass, pci.subClass",
	},
	{
		goCall: "GetCurrPcieLinkGeneration",
		anyOf: []string{
			"nvmlDeviceGetCurrPcieLinkGeneration",
			"nvmlDeviceGetCurrPcieLinkGeneration_v2",
			"nvmlDeviceGetCurrPcieLinkGeneration_v3",
		},
		serves: "pcie.link.gen.current/gpucurrent",
	},
	{
		goCall: "GetMaxPcieLinkGeneration",
		anyOf: []string{
			"nvmlDeviceGetMaxPcieLinkGeneration",
			"nvmlDeviceGetMaxPcieLinkGeneration_v2",
			"nvmlDeviceGetMaxPcieLinkGeneration_v3",
		},
		serves: "pcie.link.gen.max",
	},
	{
		goCall: "GetGpuMaxPcieLinkGeneration",
		anyOf: []string{
			"nvmlDeviceGetGpuMaxPcieLinkGeneration",
			"nvmlDeviceGetGpuMaxPcieLinkGeneration_v2",
			"nvmlDeviceGetGpuMaxPcieLinkGeneration_v3",
		},
		serves: "pcie.link.gen.gpumax",
	},
	{
		goCall: "GetCurrPcieLinkWidth",
		anyOf: []string{
			"nvmlDeviceGetCurrPcieLinkWidth",
			"nvmlDeviceGetCurrPcieLinkWidth_v2",
			"nvmlDeviceGetCurrPcieLinkWidth_v3",
		},
		serves: "pcie.link.width.current",
	},
	{
		goCall: "GetMaxPcieLinkWidth",
		anyOf: []string{
			"nvmlDeviceGetMaxPcieLinkWidth",
			"nvmlDeviceGetMaxPcieLinkWidth_v2",
			"nvmlDeviceGetMaxPcieLinkWidth_v3",
		},
		serves: "pcie.link.width.max",
	},
	{
		goCall: "GetDisplayMode",
		anyOf:  []string{"nvmlDeviceGetDisplayMode", "nvmlDeviceGetDisplayMode_v2", "nvmlDeviceGetDisplayMode_v3"},
		serves: "display_mode, display_attached",
	},
	{
		goCall: "GetPowerManagementMode",
		anyOf:  []string{"nvmlDeviceGetPowerManagementMode"},
		serves: "power.management",
	},
	{
		goCall: "GetApplicationsClock",
		anyOf:  []string{"nvmlDeviceGetApplicationsClock"},
		serves: "clocks.applications.*",
	},
	{
		goCall: "GetDefaultApplicationsClock",
		anyOf:  []string{"nvmlDeviceGetDefaultApplicationsClock"},
		serves: "clocks.default_applications.*",
	},
	{
		goCall: "GetDisplayActive",
		anyOf: []string{
			"nvmlDeviceGetDisplayActive",
			"nvmlDeviceGetDisplayActive_v2",
			"nvmlDeviceGetDisplayActive_v3",
		},
		serves: "display_active",
	},
	{
		goCall: "GetPersistenceMode",
		anyOf: []string{
			"nvmlDeviceGetPersistenceMode",
			"nvmlDeviceGetPersistenceMode_v2",
			"nvmlDeviceGetPersistenceMode_v3",
		},
		serves: "persistence_mode",
	},
	{
		goCall: "GetAddressingMode",
		anyOf: []string{
			"nvmlDeviceGetAddressingMode",
			"nvmlDeviceGetAddressingMode_v2",
			"nvmlDeviceGetAddressingMode_v3",
		},
		serves: "addressing_mode",
	},
	{
		goCall: "GetAccountingMode",
		anyOf: []string{
			"nvmlDeviceGetAccountingMode",
			"nvmlDeviceGetAccountingMode_v2",
			"nvmlDeviceGetAccountingMode_v3",
		},
		serves: "accounting.mode",
	},
	{
		goCall: "GetAccountingBufferSize",
		anyOf: []string{
			"nvmlDeviceGetAccountingBufferSize",
			"nvmlDeviceGetAccountingBufferSize_v2",
			"nvmlDeviceGetAccountingBufferSize_v3",
		},
		serves: "accounting.buffer_size",
	},
	{
		goCall: "GetDriverModel",
		anyOf:  []string{"nvmlDeviceGetDriverModel", "nvmlDeviceGetDriverModel_v2", "nvmlDeviceGetDriverModel_v3"},
		serves: "driver_model.*",
	},
	{
		goCall: "GetVbiosVersion",
		anyOf:  []string{"nvmlDeviceGetVbiosVersion", "nvmlDeviceGetVbiosVersion_v2", "nvmlDeviceGetVbiosVersion_v3"},
		serves: "vbios_version",
	},
	{
		goCall: "GetInforomImageVersion",
		anyOf: []string{
			"nvmlDeviceGetInforomImageVersion",
			"nvmlDeviceGetInforomImageVersion_v2",
			"nvmlDeviceGetInforomImageVersion_v3",
		},
		serves: "inforom.img",
	},
	{
		goCall: "GetInforomVersion",
		anyOf: []string{
			"nvmlDeviceGetInforomVersion",
			"nvmlDeviceGetInforomVersion_v2",
			"nvmlDeviceGetInforomVersion_v3",
		},
		serves: "inforom.oem/ecc/pwr",
	},
	{
		goCall: "GetGpuOperationMode",
		anyOf: []string{
			"nvmlDeviceGetGpuOperationMode",
			"nvmlDeviceGetGpuOperationMode_v2",
			"nvmlDeviceGetGpuOperationMode_v3",
		},
		serves: "gom.*",
	},
	{
		goCall: "GetFanSpeed",
		anyOf:  []string{"nvmlDeviceGetFanSpeed", "nvmlDeviceGetFanSpeed_v2", "nvmlDeviceGetFanSpeed_v3"},
		serves: "fan.speed",
	},
	{
		goCall: "GetPerformanceState",
		anyOf: []string{
			"nvmlDeviceGetPerformanceState",
			"nvmlDeviceGetPerformanceState_v2",
			"nvmlDeviceGetPerformanceState_v3",
		},
		serves: "pstate",
	},
	{
		goCall: "GetSupportedClocksEventReasons",
		anyOf: []string{
			"nvmlDeviceGetSupportedClocksEventReasons",
			"nvmlDeviceGetSupportedClocksEventReasons_v2",
			"nvmlDeviceGetSupportedClocksEventReasons_v3",
		},
		serves: "clocks_event_reasons.supported and the per-reason flags",
	},
	{
		goCall: "GetSupportedClocksThrottleReasons",
		anyOf: []string{
			"nvmlDeviceGetSupportedClocksThrottleReasons",
			"nvmlDeviceGetSupportedClocksEventReasons",
			"nvmlDeviceGetSupportedClocksEventReasons_v2",
			"nvmlDeviceGetSupportedClocksEventReasons_v3",
		},
		serves: "clocks_throttle_reasons.supported and the per-reason flags on pre-535 drivers",
	},
	{
		goCall: "GetCurrentClocksEventReasons",
		anyOf: []string{
			"nvmlDeviceGetCurrentClocksEventReasons",
			"nvmlDeviceGetCurrentClocksEventReasons_v2",
			"nvmlDeviceGetCurrentClocksEventReasons_v3",
		},
		serves: "clocks_event_reasons.active and the per-reason flags",
	},
	{
		goCall: "GetCurrentClocksThrottleReasons",
		anyOf: []string{
			"nvmlDeviceGetCurrentClocksThrottleReasons",
			"nvmlDeviceGetCurrentClocksEventReasons",
			"nvmlDeviceGetCurrentClocksEventReasons_v2",
			"nvmlDeviceGetCurrentClocksEventReasons_v3",
		},
		serves: "clocks_throttle_reasons.active and the per-reason flags on pre-535 drivers",
	},
	{
		goCall: "GetFieldValues",
		anyOf:  []string{"nvmlDeviceGetFieldValues", "nvmlDeviceGetFieldValues_v2", "nvmlDeviceGetFieldValues_v3"},
		serves: "power.draw.average/instant, temperature.memory, reason counters, gpu_recovery_action, edpp_multiplier",
	},
	{
		goCall: "GetMemoryInfo_v2",
		anyOf:  []string{"nvmlDeviceGetMemoryInfo_v2"},
		serves: "memory.*",
	},
	{
		goCall: "GetMemoryInfo",
		anyOf:  []string{"nvmlDeviceGetMemoryInfo", "nvmlDeviceGetMemoryInfo_v2"},
		serves: "memory.total, memory.used, memory.free on pre-510 drivers",
	},
	{
		goCall: "GetComputeMode",
		anyOf:  []string{"nvmlDeviceGetComputeMode", "nvmlDeviceGetComputeMode_v2", "nvmlDeviceGetComputeMode_v3"},
		serves: "compute_mode",
	},
	{
		goCall: "GetCudaComputeCapability",
		anyOf: []string{
			"nvmlDeviceGetCudaComputeCapability",
			"nvmlDeviceGetCudaComputeCapability_v2",
			"nvmlDeviceGetCudaComputeCapability_v3",
		},
		serves: "compute_cap",
	},
	{
		goCall: "GetUtilizationRates",
		anyOf: []string{
			"nvmlDeviceGetUtilizationRates",
			"nvmlDeviceGetUtilizationRates_v2",
			"nvmlDeviceGetUtilizationRates_v3",
		},
		serves: "utilization.gpu/memory",
	},
	{
		goCall: "GetEncoderUtilization",
		anyOf: []string{
			"nvmlDeviceGetEncoderUtilization",
			"nvmlDeviceGetEncoderUtilization_v2",
			"nvmlDeviceGetEncoderUtilization_v3",
		},
		serves: "utilization.encoder",
	},
	{
		goCall: "GetDecoderUtilization",
		anyOf: []string{
			"nvmlDeviceGetDecoderUtilization",
			"nvmlDeviceGetDecoderUtilization_v2",
			"nvmlDeviceGetDecoderUtilization_v3",
		},
		serves: "utilization.decoder",
	},
	{
		goCall: "GetJpgUtilization",
		anyOf: []string{
			"nvmlDeviceGetJpgUtilization",
			"nvmlDeviceGetJpgUtilization_v2",
			"nvmlDeviceGetJpgUtilization_v3",
		},
		serves: "utilization.jpeg",
	},
	{
		goCall: "GetOfaUtilization",
		anyOf: []string{
			"nvmlDeviceGetOfaUtilization",
			"nvmlDeviceGetOfaUtilization_v2",
			"nvmlDeviceGetOfaUtilization_v3",
		},
		serves: "utilization.ofa",
	},
	{
		goCall: "GetEncoderStats",
		anyOf:  []string{"nvmlDeviceGetEncoderStats", "nvmlDeviceGetEncoderStats_v2", "nvmlDeviceGetEncoderStats_v3"},
		serves: "encoder.stats.*",
	},
	{
		goCall: "GetDramEncryptionMode",
		anyOf: []string{
			"nvmlDeviceGetDramEncryptionMode",
			"nvmlDeviceGetDramEncryptionMode_v2",
			"nvmlDeviceGetDramEncryptionMode_v3",
		},
		serves: "dramEncryption.mode.*",
	},
	{
		goCall: "GetEccMode",
		anyOf:  []string{"nvmlDeviceGetEccMode", "nvmlDeviceGetEccMode_v2", "nvmlDeviceGetEccMode_v3"},
		serves: "ecc.mode.*",
	},
	{
		goCall: "GetMemoryErrorCounter",
		anyOf: []string{
			"nvmlDeviceGetMemoryErrorCounter",
			"nvmlDeviceGetMemoryErrorCounter_v2",
			"nvmlDeviceGetMemoryErrorCounter_v3",
		},
		serves: "ecc.errors.* per location",
	},
	{
		goCall: "GetTotalEccErrors",
		anyOf: []string{
			"nvmlDeviceGetTotalEccErrors",
			"nvmlDeviceGetTotalEccErrors_v2",
			"nvmlDeviceGetTotalEccErrors_v3",
		},
		serves: "ecc.errors.*.total",
	},
	{
		goCall: "GetSramEccErrorStatus",
		anyOf: []string{
			"nvmlDeviceGetSramEccErrorStatus",
			"nvmlDeviceGetSramEccErrorStatus_v2",
			"nvmlDeviceGetSramEccErrorStatus_v3",
		},
		serves: "ecc.errors.*.sram.* detail",
	},
	{
		goCall: "GetRetiredPages",
		anyOf:  []string{"nvmlDeviceGetRetiredPages", "nvmlDeviceGetRetiredPages_v2", "nvmlDeviceGetRetiredPages_v3"},
		serves: "retired_pages counts",
	},
	{
		goCall: "GetRetiredPagesPendingStatus",
		anyOf: []string{
			"nvmlDeviceGetRetiredPagesPendingStatus",
			"nvmlDeviceGetRetiredPagesPendingStatus_v2",
			"nvmlDeviceGetRetiredPagesPendingStatus_v3",
		},
		serves: "retired_pages.pending",
	},
	{
		goCall: "GetRemappedRows",
		anyOf:  []string{"nvmlDeviceGetRemappedRows", "nvmlDeviceGetRemappedRows_v2", "nvmlDeviceGetRemappedRows_v3"},
		serves: "remapped_rows.*",
	},
	{
		goCall: "GetRowRemapperHistogram",
		anyOf: []string{
			"nvmlDeviceGetRowRemapperHistogram",
			"nvmlDeviceGetRowRemapperHistogram_v2",
			"nvmlDeviceGetRowRemapperHistogram_v3",
		},
		serves: "remapped_rows.histogram.*",
	},
	{
		goCall: "GetTemperature",
		anyOf:  []string{"nvmlDeviceGetTemperature", "nvmlDeviceGetTemperature_v2", "nvmlDeviceGetTemperature_v3"},
		serves: "temperature.gpu",
	},
	{
		goCall: "GetMarginTemperature",
		anyOf: []string{
			"nvmlDeviceGetMarginTemperature",
			"nvmlDeviceGetMarginTemperature_v2",
			"nvmlDeviceGetMarginTemperature_v3",
		},
		serves: "temperature.gpu.tlimit",
	},
	{
		goCall: "GetPowerUsage",
		anyOf:  []string{"nvmlDeviceGetPowerUsage", "nvmlDeviceGetPowerUsage_v2", "nvmlDeviceGetPowerUsage_v3"},
		serves: "power.draw",
	},
	{
		goCall: "GetPowerManagementLimit",
		anyOf: []string{
			"nvmlDeviceGetPowerManagementLimit",
			"nvmlDeviceGetPowerManagementLimit_v2",
			"nvmlDeviceGetPowerManagementLimit_v3",
		},
		serves: "power.limit",
	},
	{
		goCall: "GetEnforcedPowerLimit",
		anyOf: []string{
			"nvmlDeviceGetEnforcedPowerLimit",
			"nvmlDeviceGetEnforcedPowerLimit_v2",
			"nvmlDeviceGetEnforcedPowerLimit_v3",
		},
		serves: "enforced.power.limit",
	},
	{
		goCall: "GetPowerManagementDefaultLimit",
		anyOf: []string{
			"nvmlDeviceGetPowerManagementDefaultLimit",
			"nvmlDeviceGetPowerManagementDefaultLimit_v2",
			"nvmlDeviceGetPowerManagementDefaultLimit_v3",
		},
		serves: "power.default_limit",
	},
	{
		goCall: "GetPowerManagementLimitConstraints",
		anyOf: []string{
			"nvmlDeviceGetPowerManagementLimitConstraints",
			"nvmlDeviceGetPowerManagementLimitConstraints_v2",
			"nvmlDeviceGetPowerManagementLimitConstraints_v3",
		},
		serves: "power.min_limit/max_limit",
	},
	{
		goCall: "GetClockInfo",
		anyOf:  []string{"nvmlDeviceGetClockInfo", "nvmlDeviceGetClockInfo_v2", "nvmlDeviceGetClockInfo_v3"},
		serves: "clocks.current.*",
	},
	{
		goCall: "GetMaxClockInfo",
		anyOf:  []string{"nvmlDeviceGetMaxClockInfo", "nvmlDeviceGetMaxClockInfo_v2", "nvmlDeviceGetMaxClockInfo_v3"},
		serves: "clocks.max.*",
	},
	{
		goCall: "GetMigMode",
		anyOf:  []string{"nvmlDeviceGetMigMode", "nvmlDeviceGetMigMode_v2", "nvmlDeviceGetMigMode_v3"},
		serves: "mig.mode.*",
	},
	{
		goCall: "GetGspFirmwareMode",
		anyOf: []string{
			"nvmlDeviceGetGspFirmwareMode",
			"nvmlDeviceGetGspFirmwareMode_v2",
			"nvmlDeviceGetGspFirmwareMode_v3",
		},
		serves: "gsp.mode.*",
	},
	{
		goCall: "GetC2cModeInfoV",
		anyOf:  []string{"nvmlDeviceGetC2cModeInfoV", "nvmlDeviceGetC2cModeInfoV_v2", "nvmlDeviceGetC2cModeInfoV_v3"},
		serves: "c2c.mode",
	},
	{
		goCall: "GetConfComputeProtectedMemoryUsage",
		anyOf: []string{
			"nvmlDeviceGetConfComputeProtectedMemoryUsage",
			"nvmlDeviceGetConfComputeProtectedMemoryUsage_v2",
			"nvmlDeviceGetConfComputeProtectedMemoryUsage_v3",
		},
		serves: "protected_memory.*",
	},
	{
		goCall: "GetGpuFabricInfoV",
		anyOf: []string{
			"nvmlDeviceGetGpuFabricInfoV",
			"nvmlDeviceGetGpuFabricInfoV_v2",
			"nvmlDeviceGetGpuFabricInfoV_v3",
		},
		serves: "fabric.*",
	},
	{
		goCall: "GetPlatformInfo",
		anyOf:  []string{"nvmlDeviceGetPlatformInfo", "nvmlDeviceGetPlatformInfo_v2", "nvmlDeviceGetPlatformInfo_v3"},
		serves: "platform.*",
	},
	{goCall: "GetHostname_v1", anyOf: []string{"nvmlDeviceGetHostname_v1"}, serves: "hostname"},
	{
		goCall: "GetComputeRunningProcesses",
		anyOf: []string{
			"nvmlDeviceGetComputeRunningProcesses",
			"nvmlDeviceGetComputeRunningProcesses_v2",
			"nvmlDeviceGetComputeRunningProcesses_v3",
		},
		serves: "per-process metrics",
	},
	{
		goCall: "GetGraphicsRunningProcesses",
		anyOf: []string{
			"nvmlDeviceGetGraphicsRunningProcesses",
			"nvmlDeviceGetGraphicsRunningProcesses_v2",
			"nvmlDeviceGetGraphicsRunningProcesses_v3",
		},
		serves: "per-process metrics",
	},
	{
		goCall: "GetMPSComputeRunningProcesses",
		anyOf: []string{
			"nvmlDeviceGetMPSComputeRunningProcesses",
			"nvmlDeviceGetMPSComputeRunningProcesses_v2",
			"nvmlDeviceGetMPSComputeRunningProcesses_v3",
		},
		serves: "per-process metrics (CUDA MPS)",
	},
	{
		goCall: "GetProcessUtilization",
		anyOf:  []string{"nvmlDeviceGetProcessUtilization"},
		serves: "per-process utilization metrics",
	},
	{
		goCall: "GetFanControlPolicy_v2",
		anyOf:  []string{"nvmlDeviceGetFanControlPolicy_v2"},
		serves: "fan_control_policy",
	},
	{
		goCall: "GetPowerMizerMode_v1",
		anyOf:  []string{"nvmlDeviceGetPowerMizerMode_v1"},
		serves: "power_mizer_mode",
	},
	{
		goCall: "GetRepairStatus",
		anyOf:  []string{"nvmlDeviceGetRepairStatus"},
		serves: "repair_pending",
	},
	{
		goCall: "GetUnrepairableMemoryFlag_v1",
		anyOf:  []string{"nvmlDeviceGetUnrepairableMemoryFlag_v1"},
		serves: "unrepairable_memory",
	},
	{
		goCall: "GetVirtualizationMode",
		anyOf:  []string{"nvmlDeviceGetVirtualizationMode"},
		serves: "virtualization_mode",
	},
	{
		goCall: "GetNvLinkState",
		anyOf:  []string{"nvmlDeviceGetNvLinkState"},
		serves: "nvlink_active_links",
	},
	{
		goCall: "deviceGetActiveVgpus",
		anyOf:  []string{"nvmlDeviceGetActiveVgpus"},
		serves: "vgpu_instance_* and vgpu_instances",
	},
	{
		goCall: "deviceGetVgpuUtilization",
		anyOf:  []string{"nvmlDeviceGetVgpuUtilization"},
		serves: "vgpu_instance_utilization_*_ratio on drivers older than R550",
	},
	{
		// absent before R550: the call site probes the export and falls
		// back to deviceGetVgpuUtilization.
		goCall: "deviceGetVgpuInstancesUtilizationInfo",
		anyOf:  []string{"nvmlDeviceGetVgpuInstancesUtilizationInfo"},
		serves: "vgpu_instance_utilization_*_ratio (including jpeg and ofa)",
	},
	{
		goCall: "vgpuInstanceGetVMID",
		anyOf:  []string{"nvmlVgpuInstanceGetVmID"},
		serves: "vgpu_instance_* vm_uuid label",
	},
	{
		goCall: "vgpuInstanceGetUUID",
		anyOf:  []string{"nvmlVgpuInstanceGetUUID"},
		serves: "vgpu_instance_* vgpu_uuid label",
	},
	{
		goCall: "vgpuInstanceGetMdevUUID",
		anyOf:  []string{"nvmlVgpuInstanceGetMdevUUID"},
		serves: "vgpu_instance_info mdev_uuid label",
	},
	{
		goCall: "vgpuInstanceGetType",
		anyOf:  []string{"nvmlVgpuInstanceGetType"},
		serves: "vgpu_instance_info type label and vgpu_instance_memory_total_bytes",
	},
	{
		goCall: "vgpuInstanceGetFbUsage",
		anyOf:  []string{"nvmlVgpuInstanceGetFbUsage"},
		serves: "vgpu_instance_memory_used_bytes",
	},
	{
		// absent before R525: the call site probes the export and leaves
		// the license series out.
		goCall: "vgpuInstanceGetLicenseInfo",
		anyOf:  []string{"nvmlVgpuInstanceGetLicenseInfo_v2"},
		serves: "vgpu_instance_licensed",
	},
	{
		goCall: "vgpuTypeGetName",
		anyOf:  []string{"nvmlVgpuTypeGetName"},
		serves: "the type label of vgpu_instance_info and vgpu_type_max_instances",
	},
	{
		goCall: "vgpuTypeGetFramebufferSize",
		anyOf:  []string{"nvmlVgpuTypeGetFramebufferSize"},
		serves: "vgpu_instance_memory_total_bytes",
	},
	{
		goCall: "vgpuTypeGetMaxInstances",
		anyOf:  []string{"nvmlVgpuTypeGetMaxInstances"},
		serves: "vgpu_type_max_instances",
	},
}
