//go:build gpu && ((linux && cgo) || windows)

package integration_test

import (
	"context"
	"log/slog"
	"math"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/neilotoole/slogt/v2"
	"github.com/stretchr/testify/require"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/exporter"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvidiasmi"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvmlnative"
)

// TestBackendParityOnRealGPU is the live consistency oracle: on a machine
// with an NVIDIA driver it collects the same fields through the exec backend
// and the nvml backend and requires the results to match. It never runs in
// regular CI (build tag gpu); every GPU box session should run it:
//
//	go test -tags gpu ./internal/integration/ -run TestBackendParity -v
//
// Sampling is bracketed (exec, native, exec): stable fields must match one of
// the exec brackets (or fall within nvidia-smi's display quantization step),
// volatile fields must fall inside the bracket range, and any field exec
// serves must also be served by nvml.
//
//nolint:paralleltest // deliberately serial: both tests own the real GPU and NVML lifecycle
func TestBackendParityOnRealGPU(t *testing.T) {
	logger := slogt.New(t)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	resolved, err := nvidiasmi.ResolveFields(
		ctx, nvidiasmi.DefaultCommand, "AUTO", "", 30*time.Second, nvidiasmi.DefaultRunFunc, logger)
	require.NoError(t, err, "is nvidia-smi available on this machine?")

	backend, err := nvmlnative.New(logger)
	require.NoError(t, err, "is the NVIDIA driver library available on this machine?")

	t.Cleanup(backend.Close)

	nativeResolved, err := nvmlnative.Resolve("AUTO", "", backend.DriverVersion(), logger)
	require.NoError(t, err)

	// bracketed sampling: exec, native, exec
	execBefore, procsBefore := sampleExecWithProcesses(ctx, t, resolved, logger)

	nativeReading, _, err := backend.QueryFunc(nativeResolved, nvmlnative.CollectOptions{
		ComputeApps:  true,
		GraphicsApps: true,
	})(ctx)
	require.NoError(t, err)

	execAfter, procsAfter := sampleExecWithProcesses(ctx, t, resolved, logger)

	native := nativeReading.Table
	require.NotNil(t, native)
	require.Len(t, native.Rows, len(execBefore.Rows),
		"the two backends see a different number of GPUs")

	compareAllFields(t, resolved, execBefore, native, execAfter)

	require.True(t, nativeReading.AppsSuccess, "native compute apps collection failed: %v", nativeReading.AppsErr)
	require.True(
		t, nativeReading.GraphicsAppsSuccess,
		"native graphics apps collection failed: %v", nativeReading.GraphicsAppsErr,
	)
	compareApps(t, "compute", procsBefore.Compute, nativeReading.Apps, procsAfter.Compute)
	compareApps(t, "graphics", procsBefore.Graphics, nativeReading.GraphicsApps, procsAfter.Graphics)
}

func sampleExecWithProcesses(
	ctx context.Context,
	t *testing.T,
	resolved nvidiasmi.ResolvedFields,
	logger *slog.Logger,
) (*nvidiasmi.Table, nvidiasmi.ProcessList) {
	t.Helper()

	table := queryExec(ctx, t, resolved)
	procs, err := nvidiasmi.QueryProcesses(
		ctx, nvidiasmi.DefaultCommand, table, nvidiasmi.DefaultRunFunc, logger,
	)
	require.NoError(t, err)

	return table, procs
}

func compareAllFields(
	t *testing.T,
	resolved nvidiasmi.ResolvedFields,
	execBefore, native, execAfter *nvidiasmi.Table,
) {
	t.Helper()

	nativeByUUID := rowsByUUID(t, native)
	execAfterByUUID := rowsByUUID(t, execAfter)
	failures := 0

	for uuid, beforeRow := range rowsByUUID(t, execBefore) {
		nativeRow, ok := nativeByUUID[uuid]
		require.True(t, ok, "GPU %s is missing from the native backend's table", uuid)

		afterRow, ok := execAfterByUUID[uuid]
		require.True(t, ok, "GPU %s is missing from the second exec sample", uuid)

		for _, qField := range resolved.Query {
			failures += compareField(t, uuid, qField, beforeRow, nativeRow, afterRow)
			if failures > maxReportedMismatches {
				t.Fatalf("too many mismatches (%d), aborting the field walk", failures)
			}
		}
	}
}

const maxReportedMismatches = 25

// volatileFieldPrefixes are readings that legitimately change between the
// bracket samples; their numeric values must fall inside the bracket, and
// their non-numeric states must match one of the brackets. The classes are
// the ones established by the H100 diff sessions.
var volatileFieldPrefixes = []string{
	"timestamp", "temperature.", "power.draw", "module.power.draw", "utilization.", "clocks.current.",
	"memory.used", "memory.free", "fan.speed", "pstate", "encoder.stats.",
	"clocks_event_reasons", "clocks_throttle_reasons", "ecc.errors.",
	"gpu_uptime", "bbx.time_run",
	"pcie.link.gen.current", "pcie.link.gen.gpucurrent", "pcie.link.width.current",
}

func isVolatileField(q nvidiasmi.QField) bool {
	for _, prefix := range volatileFieldPrefixes {
		if strings.HasPrefix(string(q), prefix) {
			return true
		}
	}

	return false
}

// compareField checks one field of one GPU across the bracket, returning the
// number of mismatches reported.
//
//nolint:cyclop,funlen // one linear pass over the comparison rules keeps them readable
func compareField(
	t *testing.T,
	uuid string,
	qField nvidiasmi.QField,
	before, native, after nvidiasmi.Row,
) int {
	t.Helper()

	beforeCell, inExec := before.QFieldToCells[qField]
	nativeCell, inNative := native.QFieldToCells[qField]

	afterCell := after.QFieldToCells[qField]

	switch {
	case inExec && !inNative:
		// exec advertises a field the catalog lacks: drift when either
		// bracket carries a real value and the gap is not a recorded
		// deferral (mirrors the corpus test's rule for new fields)
		realValue := !isAbsentValue(beforeCell.RawValue) || !isAbsentValue(afterCell.RawValue)

		switch {
		case realValue && !nvmlnative.IsDeferredField(qField):
			t.Errorf("exec exports a field the nvml backend does not serve\n"+
				"  gpu: %s\n  field: %s\n  exec values: %q / %q\n"+
				"  fix: add it to the catalog in internal/nvmlnative, or record the deferral",
				uuid, qField, beforeCell.RawValue, afterCell.RawValue)

			return 1
		case realValue:
			t.Logf("recorded deferral with real values on this hardware: %s (%q)", qField, beforeCell.RawValue)
		}

		return 0
	case !inExec:
		return 0
	}

	execAbsent := isAbsentValue(beforeCell.RawValue) && isAbsentValue(afterCell.RawValue)
	nativeAbsent := isAbsentValue(nativeCell.RawValue)

	execDeprecated := beforeCell.RawValue == deprecatedToken ||
		afterCell.RawValue == deprecatedToken
	if execDeprecated && !nativeAbsent {
		t.Logf("nvml serves a value for a field nvidia-smi marks deprecated: %s (nvml=%q, exec=%q)",
			qField, nativeCell.RawValue, beforeCell.RawValue)

		return 0
	}

	if !execAbsent && nativeAbsent {
		t.Errorf("field present in exec is absent in the nvml backend\n"+
			"  gpu: %s\n  field: %s\n  exec: %q / %q\n  nvml: %q\n"+
			"  fix: the error-to-token mapping or the collector for this field in internal/nvmlnative",
			uuid, qField, beforeCell.RawValue, afterCell.RawValue, nativeCell.RawValue)

		return 1
	}

	if execAbsent && !nativeAbsent {
		t.Logf("nvml serves a value for a field absent in exec: %s (nvml=%q, exec=%q)",
			qField, nativeCell.RawValue, beforeCell.RawValue)

		return 0
	}

	if nativeAbsent {
		return 0
	}

	if !isVolatileField(qField) {
		if nativeCell.RawValue != beforeCell.RawValue &&
			nativeCell.RawValue != afterCell.RawValue &&
			!matchesWithinExecQuantization(beforeCell.RawValue, nativeCell.RawValue) &&
			!matchesWithinExecQuantization(afterCell.RawValue, nativeCell.RawValue) {
			t.Errorf("stable field value mismatch\n"+
				"  gpu: %s\n  field: %s\n  exec: %q / %q\n  nvml: %q\n"+
				"  fix: the formatter for this field in internal/nvmlnative (format.go, backend_nvml.go)",
				uuid, qField, beforeCell.RawValue, afterCell.RawValue, nativeCell.RawValue)

			return 1
		}

		return 0
	}

	return compareVolatile(t, uuid, qField, beforeCell.RawValue, nativeCell.RawValue, afterCell.RawValue)
}

func parseNumericAndSuffix(raw string) (float64, string, bool) {
	num, ok := parseNumeric(raw)
	if !ok {
		return 0, "", false
	}

	return num, numericValueRegex.ReplaceAllString(strings.TrimSpace(raw), ""), true
}

// matchesWithinExecQuantization reports whether native matches execVal within
// nvidia-smi's display quantization step (1 MiB ceiling on device memory,
// 0.01 W rounding on power, 1 us truncation on durations) while carrying the
// identical unit suffix.
func matchesWithinExecQuantization(execVal, nativeVal string) bool {
	execNum, execSuffix, execOK := parseNumericAndSuffix(execVal)

	nativeNum, nativeSuffix, nativeOK := parseNumericAndSuffix(nativeVal)
	if !execOK || !nativeOK || execSuffix != nativeSuffix {
		return false
	}

	switch execSuffix {
	case " MiB":
		// nvidia-smi ceils device memory to whole MiB, so native lies in (exec-1, exec]
		return nativeNum <= execNum && nativeNum > execNum-1.0
	case " W", " %":
		// nvidia-smi rounds milliwatts and percentages to 2 decimal places
		return math.Abs(nativeNum-execNum) <= 0.0051
	case " us":
		// nvidia-smi truncates nanoseconds to whole microseconds
		return nativeNum >= execNum && nativeNum < execNum+1.0
	default:
		return false
	}
}

var timestampShapeRegex = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}\.\d{3}$`)

// compareVolatile checks a volatile reading: the non-numeric remainder (the
// unit suffix) must match a bracket byte for byte, since that is where
// format drift lives; the numeric part must fall inside the bracket range,
// which may legitimately move. States must equal one of the brackets.
//
//nolint:cyclop,funlen // one linear pass over the comparison rules keeps them readable
func compareVolatile(t *testing.T, uuid string, qField nvidiasmi.QField, before, native, after string) int {
	t.Helper()

	if qField == "timestamp" {
		// wall-clock values always differ; only the shape is the contract
		if !timestampShapeRegex.MatchString(strings.TrimSpace(native)) {
			t.Errorf("timestamp shape mismatch\n  gpu: %s\n  nvml: %q\n"+
				"  fix: the timestamp layout in internal/nvmlnative/format.go", uuid, native)

			return 1
		}

		return 0
	}

	// hex bitmasks (clock reason masks) are states, not magnitudes: a
	// numeric-prefix parse would truncate 0x... to 0 and compare nothing
	if strings.HasPrefix(strings.TrimSpace(native), "0x") ||
		strings.HasPrefix(strings.TrimSpace(before), "0x") {
		if native != before && native != after {
			t.Errorf("volatile bitmask mismatch\n"+
				"  gpu: %s\n  field: %s\n  exec: %q / %q\n  nvml: %q\n"+
				"  fix: the mask formatting for this field in internal/nvmlnative",
				uuid, qField, before, after, native)

			return 1
		}

		return 0
	}

	// Require the "P" prefix on all three before stripping it, so a native
	// reading missing the prefix still fails the comparison.
	if qField == "pstate" &&
		strings.HasPrefix(strings.TrimSpace(before), "P") &&
		strings.HasPrefix(strings.TrimSpace(native), "P") &&
		strings.HasPrefix(strings.TrimSpace(after), "P") {
		before = strings.TrimPrefix(strings.TrimSpace(before), "P")
		native = strings.TrimPrefix(strings.TrimSpace(native), "P")
		after = strings.TrimPrefix(strings.TrimSpace(after), "P")
	}

	beforeNum, beforeOK := parseNumeric(before)
	nativeNum, nativeOK := parseNumeric(native)
	afterNum, afterOK := parseNumeric(after)

	if nativeOK {
		nativeSuffix := numericValueRegex.ReplaceAllString(strings.TrimSpace(native), "")
		beforeSuffix := numericValueRegex.ReplaceAllString(strings.TrimSpace(before), "")
		afterSuffix := numericValueRegex.ReplaceAllString(strings.TrimSpace(after), "")

		if nativeSuffix != beforeSuffix && nativeSuffix != afterSuffix {
			t.Errorf("unit or format suffix mismatch on a volatile field\n"+
				"  gpu: %s\n  field: %s\n  exec: %q / %q\n  nvml: %q\n"+
				"  fix: the formatter for this field in internal/nvmlnative/format.go",
				uuid, qField, before, after, native)

			return 1
		}
	}

	if !beforeOK || !afterOK || !nativeOK {
		// non-numeric volatile state (pstate, reason flags): any bracket match is fine
		if native != before && native != after {
			t.Errorf("volatile state mismatch\n"+
				"  gpu: %s\n  field: %s\n  exec: %q / %q\n  nvml: %q\n"+
				"  fix: the enum spelling for this field in internal/nvmlnative/format.go",
				uuid, qField, before, after, native)

			return 1
		}

		return 0
	}

	low, high := beforeNum, afterNum
	if low > high {
		low, high = high, low
	}

	// one quantization step of slack: readings like power jump by fractions
	// while brackets are ~tens of milliseconds apart
	tolerance := 0.011 + (high-low)*0.05

	if nativeNum < low-tolerance-absoluteSlack(qField) || nativeNum > high+tolerance+absoluteSlack(qField) {
		t.Errorf("volatile value outside the sampling bracket\n"+
			"  gpu: %s\n  field: %s\n  exec bracket: %q .. %q\n  nvml: %q\n"+
			"  fix: the unit or scale conversion for this field in internal/nvmlnative",
			uuid, qField, before, after, native)

		return 1
	}

	return 0
}

// absoluteSlack widens the bracket for readings that legitimately move fast.
func absoluteSlack(qField nvidiasmi.QField) float64 {
	switch {
	case strings.HasPrefix(string(qField), "clocks.current."):
		return 500 // MHz; clocks can step several bins between samples
	case strings.HasPrefix(string(qField), "utilization."):
		return 100 // percent; utilization can swing fully between samples
	case strings.HasPrefix(string(qField), "power.draw"),
		strings.HasPrefix(string(qField), "module.power.draw"):
		return 50 // watts
	case strings.HasPrefix(string(qField), "memory."):
		return 512 // MiB; allocations move between samples
	case strings.HasPrefix(string(qField), "temperature."):
		return 3 // degrees
	default:
		return 1
	}
}

var numericValueRegex = regexp.MustCompile(`^[+-]?(\d*[.])?\d+`)

func parseNumeric(raw string) (float64, bool) {
	match := numericValueRegex.FindString(strings.TrimSpace(raw))
	if match == "" {
		return 0, false
	}

	value, err := strconv.ParseFloat(match, 64)

	return value, err == nil
}

const deprecatedToken = "[Requested functionality has been deprecated]"

func isAbsentValue(raw string) bool {
	if nvidiasmi.IsKnownAbsentValue(raw) {
		return true
	}

	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "[requested functionality has been deprecated]", "[function not found]":
		return true
	default:
		return false
	}
}

func queryExec(ctx context.Context, t *testing.T, resolved nvidiasmi.ResolvedFields) *nvidiasmi.Table {
	t.Helper()

	table, _, err := nvidiasmi.Query(ctx, nvidiasmi.DefaultCommand, resolved.Query, nvidiasmi.DefaultRunFunc)
	require.NoError(t, err)

	return table
}

func rowsByUUID(t *testing.T, table *nvidiasmi.Table) map[string]nvidiasmi.Row {
	t.Helper()

	rows := make(map[string]nvidiasmi.Row, len(table.Rows))
	for _, row := range table.Rows {
		uuid := nvidiasmi.NormalizeUUID(row.QFieldToCells[nvidiasmi.UUIDQField].RawValue)
		rows[uuid] = row
	}

	return rows
}

// compareApps checks every process present in both exec brackets: it must
// appear in the native reading with a matching process name and MIG
// attribution, and when its used_gpu_memory is unchanged across the bracket the
// native value must lie within [execMiB, execMiB+1). Processes that start,
// exit, or resize between the brackets are skipped so live background activity
// cannot flake the check.
func compareApps(t *testing.T, kind string, before, native, after []nvidiasmi.ComputeApp) {
	t.Helper()

	nativeByKey := appsByUUIDAndPID(native)
	afterByKey := appsByUUIDAndPID(after)

	for key, beforeApp := range appsByUUIDAndPID(before) {
		afterApp, ok := afterByKey[key]
		if !ok {
			continue
		}

		nativeApp, ok := nativeByKey[key]
		if !ok {
			t.Errorf("%s app %s (%s) present in both exec brackets is missing from the native backend",
				kind, key, beforeApp.ProcessName)

			continue
		}

		compareAppEntry(t, kind, key, beforeApp, nativeApp, afterApp)
	}
}

func compareAppEntry(t *testing.T, kind, key string, beforeApp, nativeApp, afterApp nvidiasmi.ComputeApp) {
	t.Helper()

	if nativeApp.ProcessName != beforeApp.ProcessName && nativeApp.ProcessName != afterApp.ProcessName {
		t.Errorf("%s app %s process_name mismatch: exec before=%q after=%q, native=%q",
			kind, key, beforeApp.ProcessName, afterApp.ProcessName, nativeApp.ProcessName)
	}

	if beforeApp.GPUInstanceID == afterApp.GPUInstanceID &&
		nativeApp.GPUInstanceID != beforeApp.GPUInstanceID {
		t.Errorf("%s app %s gpu_instance_id mismatch: exec=%q, native=%q",
			kind, key, beforeApp.GPUInstanceID, nativeApp.GPUInstanceID)
	}

	if beforeApp.ComputeInstanceID == afterApp.ComputeInstanceID &&
		nativeApp.ComputeInstanceID != beforeApp.ComputeInstanceID {
		t.Errorf("%s app %s compute_instance_id mismatch: exec=%q, native=%q",
			kind, key, beforeApp.ComputeInstanceID, nativeApp.ComputeInstanceID)
	}

	if beforeApp.UsedMemory == afterApp.UsedMemory &&
		!matchesExecAppMemory(beforeApp.UsedMemory, nativeApp.UsedMemory) {
		t.Errorf("%s app %s (%s) used_gpu_memory mismatch: exec=%q, native=%q",
			kind, key, beforeApp.ProcessName, beforeApp.UsedMemory, nativeApp.UsedMemory)
	}
}

func matchesExecAppMemory(execMem, nativeMem string) bool {
	if execMem == nativeMem {
		return true
	}

	execMiB, execSuffix, execOK := parseNumericAndSuffix(execMem)

	nativeMiB, nativeSuffix, nativeOK := parseNumericAndSuffix(nativeMem)
	if !execOK || !nativeOK {
		return false
	}

	// nvidia-smi floors per-process memory to whole MiB, while nvml preserves
	// exact bytes as fractional MiB in [execMiB, execMiB+1).
	return execSuffix == " MiB" && nativeSuffix == " MiB" &&
		nativeMiB >= execMiB && nativeMiB < execMiB+1.0
}

func appsByUUIDAndPID(apps []nvidiasmi.ComputeApp) map[string]nvidiasmi.ComputeApp {
	byKey := make(map[string]nvidiasmi.ComputeApp, len(apps))
	for _, app := range apps {
		byKey[app.GPUUUID+":"+app.PID] = app
	}

	return byKey
}

// TestBackendMetricFamilyParityOnRealGPU compares the rendered metric surface
// of the two backends: for every family both serve, the full series identity
// set (family plus complete label name/value pairs) must be equal, so a
// naming or labeling regression cannot hide behind matching raw values. A
// family only exec serves is a failure unless it derives from a field the
// catalog knowingly lacks, in which case it is reported, mirroring the
// corpus drift rule.
//
//nolint:paralleltest // deliberately serial: both tests own the real GPU and NVML lifecycle
func TestBackendMetricFamilyParityOnRealGPU(t *testing.T) {
	execFamilies := scrapeBackend(t, "exec")
	nativeFamilies := scrapeBackend(t, "nvml")

	// the per-backend status families are the one intended difference
	delete(execFamilies, "nvidia_smi_command_exit_code")
	delete(nativeFamilies, "nvidia_smi_nvml_return_code")

	// the always-on nvml-only families must be present, not merely allowed:
	// a silently broken extras path must not pass as an accepted absence
	// (the energy counter requires Volta or newer, which every GPU box
	// qualifies as)
	for _, family := range []string{
		"nvidia_smi_energy_joules_total",
		"nvidia_smi_pcie_replays_total",
		"nvidia_smi_pcie_replay_rollovers_total",
		"nvidia_smi_xid_watcher_enabled",
		"nvidia_smi_bar1_memory_",
		"nvidia_smi_temperature_threshold_",
		"nvidia_smi_power_source",
	} {
		if !hasFamilyWithPrefix(nativeFamilies, family) {
			t.Errorf("nvml-only metric family missing from the nvml backend: %s", family)
		}
	}

	if _, hasFans := execFamilies["nvidia_smi_fan_speed_ratio"]; hasFans {
		for _, family := range []string{
			"nvidia_smi_fan_speed_current_ratio",
			"nvidia_smi_fan_speed_target_ratio",
		} {
			if _, ok := nativeFamilies[family]; !ok {
				t.Errorf("nvml fan metric family missing on a GPU with fans: %s", family)
			}
		}
	}

	// cuda_version is derived independently per backend (the nvidia-smi
	// --version text vs the NVML call), so a mismatch would fail the whole
	// gpu_info family with a message that never mentions it; compare the
	// label explicitly instead
	execCuda := cudaVersionValues(execFamilies)
	require.NotContains(t, execCuda, "",
		"the exec backend parsed no CUDA version from nvidia-smi --version")
	require.Equal(t, execCuda, cudaVersionValues(nativeFamilies),
		"the two backends disagree on the cuda_version label")

	assertOptInPCIeAndAppFamilies(t)

	deferred := deferredFamilies(t)

	compareFamiliesExecToNVML(t, execFamilies, nativeFamilies, deferred)
	compareFamiliesNVMLToExec(t, execFamilies, nativeFamilies)
}

func assertOptInPCIeAndAppFamilies(t *testing.T) {
	t.Helper()

	pcieFamilies := scrapeBackend(t, "nvml", "--collect.pcie-throughput")
	for _, family := range []string{
		"nvidia_smi_pcie_throughput_tx_bytes_per_second",
		"nvidia_smi_pcie_throughput_rx_bytes_per_second",
	} {
		if _, ok := pcieFamilies[family]; !ok {
			t.Errorf("metric family missing with --collect.pcie-throughput: %s", family)
		}
	}

	for _, backendName := range []string{"exec", "nvml"} {
		appFamilies := scrapeBackend(
			t, backendName,
			"--collect.compute-apps", "--collect.graphics-apps", "--collect.compute-apps-mig",
		)
		for _, family := range []string{
			"nvidia_smi_compute_apps",
			"nvidia_smi_compute_apps_last_collect_success",
			"nvidia_smi_graphics_apps",
			"nvidia_smi_graphics_apps_last_collect_success",
		} {
			if _, ok := appFamilies[family]; !ok {
				t.Errorf("metric family missing on %s with --collect.compute-apps --collect.graphics-apps: %s",
					backendName, family)
			}
		}
	}
}

// deferredFamilies returns the metric family names derived from fields the
// nvml catalog consciously defers, so the family-level parity test treats
// them the same way TestBackendParityOnRealGPU treats them at field level.
func deferredFamilies(t *testing.T) map[string]bool {
	t.Helper()

	logger := slogt.New(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	resolved, err := nvidiasmi.ResolveFields(
		ctx, nvidiasmi.DefaultCommand, "AUTO", "", 30*time.Second, nvidiasmi.DefaultRunFunc, logger)
	require.NoError(t, err)

	families := map[string]bool{}

	for qField, rField := range resolved.Returned {
		if nvmlnative.IsDeferredField(qField) {
			name, _ := exporter.BuildFQNameAndMultiplier(exporter.DefaultPrefix, rField, logger)
			families[name] = true
		}
	}

	return families
}

// compareFamiliesExecToNVML requires every family and series the exec backend
// exports to be exported by the nvml backend too, which is the direction the
// compatibility contract is strict in.
func compareFamiliesExecToNVML(
	t *testing.T,
	execFamilies, nativeFamilies map[string]map[string]bool,
	deferred map[string]bool,
) {
	t.Helper()

	for family, execSeries := range execFamilies {
		nativeSeries, ok := nativeFamilies[family]
		if !ok {
			if deferred[family] {
				t.Logf("family only exec serves, deferred in the nvml catalog: %s", family)

				continue
			}

			t.Errorf("metric family missing from the nvml backend\n"+
				"  family: %s (%d exec series, e.g. %s)\n"+
				"  fix: the catalog or collector in internal/nvmlnative",
				family, len(execSeries), anySeries(execSeries))

			continue
		}

		for series := range execSeries {
			if _, ok := nativeSeries[series]; !ok {
				t.Errorf("series missing from the nvml backend\n  family: %s\n  series: %s\n"+
					"  fix: label construction for this family in internal/exporter or the nvml collector",
					family, series)
			}
		}

		for series := range nativeSeries {
			if _, ok := execSeries[series]; !ok {
				t.Logf("series only the nvml backend exports in shared family %s: %s", family, series)
			}
		}
	}
}

// compareFamiliesNVMLToExec reports families only the nvml backend exports,
// which is allowed only for the families exec cannot reach at all (the
// nvml-only extras and the fields nvidia-smi marks deprecated while the NVML
// library still serves them).
func compareFamiliesNVMLToExec(t *testing.T, execFamilies, nativeFamilies map[string]map[string]bool) {
	t.Helper()

	for family := range nativeFamilies {
		if _, ok := execFamilies[family]; !ok && !isNVMLOnlyFamily(family) {
			t.Errorf("metric family only the nvml backend exports\n  family: %s", family)
		}
	}
}

// nvmlOnlyFamilyPrefixes lists the metric family prefixes only the nvml
// backend serves (the extras families, plus the query fields nvidia-smi
// marks deprecated on R590+ while the NVML library still serves them). They
// are exempt from the family parity requirement in the nvml direction, nothing
// more: presence is asserted per scenario (always-on families in the default
// scrape, opt-in families under their flag), since a single list doing both
// would force every entry to appear in every scrape. Exec-only families remain
// a hard failure.
//
//nolint:gochecknoglobals // shared test fixture
var nvmlOnlyFamilyPrefixes = []string{
	"nvidia_smi_energy_joules_total",
	"nvidia_smi_pcie_replays_total",
	"nvidia_smi_pcie_replay_rollovers_total",
	"nvidia_smi_pcie_errors_total",
	"nvidia_smi_pcie_l0_to_recovery_total",
	"nvidia_smi_pcie_runtime_",
	"nvidia_smi_pcie_throughput_",
	"nvidia_smi_nvlink_",
	"nvidia_smi_c2c_links",
	"nvidia_smi_c2c_active_links",
	"nvidia_smi_c2c_throughput_",
	"nvidia_smi_perf_policy_",
	"nvidia_smi_graphics_activity_ratio",
	"nvidia_smi_sm_activity_ratio",
	"nvidia_smi_sm_occupancy_ratio",
	"nvidia_smi_tensor_activity_ratio",
	"nvidia_smi_dram_bandwidth_utilization_ratio",
	"nvidia_smi_integer_activity_ratio",
	"nvidia_smi_fp64_activity_ratio",
	"nvidia_smi_fp32_activity_ratio",
	"nvidia_smi_fp16_activity_ratio",
	// deliberately NOT a bare "nvidia_smi_mig_" prefix: the shared
	// mig.mode.* query fields render as nvidia_smi_mig_mode_*, and those
	// must stay under the parity requirement
	"nvidia_smi_mig_info",
	"nvidia_smi_mig_memory_",
	"nvidia_smi_mig_graphics_activity_ratio",
	"nvidia_smi_mig_sm_activity_ratio",
	"nvidia_smi_mig_sm_occupancy_ratio",
	"nvidia_smi_mig_tensor_activity_ratio",
	"nvidia_smi_mig_dram_bandwidth_utilization_ratio",
	"nvidia_smi_mig_integer_activity_ratio",
	"nvidia_smi_mig_fp64_activity_ratio",
	"nvidia_smi_mig_fp32_activity_ratio",
	"nvidia_smi_mig_fp16_activity_ratio",
	"nvidia_smi_mig_pcie_throughput_",
	"nvidia_smi_mig_xid_",
	"nvidia_smi_fan_speed_current_ratio",
	"nvidia_smi_fan_speed_target_ratio",
	"nvidia_smi_fan_speed_rpm",
	"nvidia_smi_fan_control_policy",
	"nvidia_smi_bar1_memory_",
	"nvidia_smi_temperature_threshold_",
	"nvidia_smi_temperature_tlimit_threshold_",
	"nvidia_smi_power_source",
	"nvidia_smi_repair_pending",
	"nvidia_smi_unrepairable_memory",
	"nvidia_smi_virtualization_mode",
	"nvidia_smi_power_mizer_mode",
	// deliberately NOT a bare "nvidia_smi_vgpu_" prefix: the shared
	// vgpu_driver_capability.* and vgpu_device_capability.* query fields
	// render as nvidia_smi_vgpu_*_capability_*, and those must stay under
	// the parity requirement. Present only on a hypervisor host in vGPU
	// mode, so nothing asserts their presence here.
	"nvidia_smi_vgpu_info",
	"nvidia_smi_vgpu_memory_",
	"nvidia_smi_vgpu_licensed",
	"nvidia_smi_vgpu_utilization_",
	"nvidia_smi_vgpu_instances",
	// xid series appear only after an event is observed, so their presence
	// is asserted by the GPU-box runbook (which triggers a real XID), not
	// here
	"nvidia_smi_xid_",
	// query fields nvidia-smi marks deprecated or omits on newer drivers while
	// NVML still serves their values
	"nvidia_smi_display_mode",
	"nvidia_smi_display_active",
	"nvidia_smi_power_management",
	"nvidia_smi_clocks_applications_graphics_clock_hz",
	"nvidia_smi_clocks_applications_memory_clock_hz",
	"nvidia_smi_clocks_default_applications_graphics_clock_hz",
	"nvidia_smi_clocks_default_applications_memory_clock_hz",
	"nvidia_smi_reset_status_",
}

func isNVMLOnlyFamily(family string) bool {
	if runtime.GOOS == "windows" &&
		(family == "nvidia_smi_pci_base_class" || family == "nvidia_smi_pci_sub_class") {
		// Windows nvidia-smi omits pci.baseClass and pci.subClass from
		// --help-query-gpu, while nvmlDeviceGetPciInfoExt in nvml.dll serves
		// both.
		return true
	}

	for _, prefix := range nvmlOnlyFamilyPrefixes {
		if strings.HasPrefix(family, prefix) {
			return true
		}
	}

	return false
}

func hasFamilyWithPrefix(families map[string]map[string]bool, prefix string) bool {
	for family := range families {
		if strings.HasPrefix(family, prefix) {
			return true
		}
	}

	return false
}

// cudaVersionValues extracts the sorted set of cuda_version label values off
// the gpu_info series.
func cudaVersionValues(families map[string]map[string]bool) []string {
	pattern := regexp.MustCompile(`cuda_version="([^"]*)"`)
	seen := map[string]bool{}

	for series := range families["nvidia_smi_gpu_info"] {
		if match := pattern.FindStringSubmatch(series); match != nil {
			seen[match[1]] = true
		}
	}

	values := make([]string, 0, len(seen))
	for value := range seen {
		values = append(values, value)
	}

	slices.Sort(values)

	return values
}

func anySeries(series map[string]bool) string {
	for s := range series {
		return s
	}

	return ""
}

// scrapeBackend runs the exporter in-process with the given backend and
// returns nvidia_smi_* family -> set of series signatures (name{labels}).
func scrapeBackend(t *testing.T, backend string, extraArgs ...string) map[string]map[string]bool {
	t.Helper()

	// startExporter injects the listen address and log level itself
	args := append([]string{"--collect.backend=" + backend}, extraArgs...)

	baseURL := startExporter(t, args...)
	body := scrape(t, baseURL)

	families := map[string]map[string]bool{}

	for line := range strings.SplitSeq(body, "\n") {
		if !strings.HasPrefix(line, "nvidia_smi_") {
			continue
		}

		// series signature: metric name plus the full label block, value cut
		signature := line
		if cut := strings.LastIndex(line, " "); cut > 0 {
			signature = line[:cut]
		}

		name := signature
		if cut := strings.IndexAny(signature, "{"); cut > 0 {
			name = signature[:cut]
		}

		if families[name] == nil {
			families[name] = map[string]bool{}
		}

		families[name][signature] = true
	}

	require.NotEmpty(t, families, "backend %s served no nvidia_smi_ metrics", backend)

	return families
}
