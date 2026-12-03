//go:build (linux && cgo) || windows

package nvmlnative

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvidiasmi"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvmlnative/nvml"
)

// Available reports whether this build carries the NVML backend.
const Available = true

// nvmlAPI is the injection seam for the package-level NVML entry points, so
// the lifecycle and collection logic is testable with the go-nvml mock
// device. Device-level getters are already behind the nvml.Device interface.
type nvmlAPI struct {
	init                              func() nvml.Return
	shutdown                          func() nvml.Return
	deviceCount                       func() (int, nvml.Return)
	deviceByIndex                     func(int) (nvml.Device, nvml.Return)
	driverVersion                     func() (string, nvml.Return)
	cudaDriverVersion                 func() (int, nvml.Return)
	processName                       func(int) (string, nvml.Return)
	validateInforom                   func(nvml.Device) nvml.Return
	deviceGetGpuUptimeV1              func(nvml.Device) (uint32, nvml.Return)
	deviceGetTemperatureV             func(nvml.Device, uint32) (int32, nvml.Return)
	deviceGetFanSpeedRPM              func(nvml.Device, int) (uint32, nvml.Return)
	deviceGetProcessesUtilizationInfo func(nvml.Device, uint64) ([]nvml.ProcessUtilizationInfo_v1, nvml.Return)
	// the GPM entry points are package-level in go-nvml AND its sample
	// mock cannot pass through the real metrics call (a private concrete
	// type assertion), so they must live on the seam
	gpmSampleAlloc  func() (nvml.GpmSample, nvml.Return)
	gpmSampleFree   func(nvml.GpmSample) nvml.Return
	gpmSampleGet    func(nvml.Device, nvml.GpmSample) nvml.Return
	gpmMigSampleGet func(nvml.Device, int, nvml.GpmSample) nvml.Return
	gpmMetricsGet   func(*nvml.GpmMetricsGetType) nvml.Return
	// eventSetCreate is package-level in go-nvml, hence on the seam; the
	// set's Wait/Free are interface methods and mock naturally
	eventSetCreate func() (nvml.EventSet, nvml.Return)
	// the host vGPU entry points identify vGPU instances and vGPU types by
	// plain numeric ids rather than device handles, so none of them can sit
	// behind the guarded device: they live on the seam, and each call site
	// probes its export first. Their names carry the handle kind so that the
	// symbol manifest cannot mistake vgpuInstanceGetUUID for the device's
	// GetUUID.
	deviceGetActiveVgpus                  func(nvml.Device) ([]uint32, nvml.Return)
	deviceGetVgpuUtilization              func(nvml.Device, uint64) (uint32, []nvml.VgpuInstanceUtilization, nvml.Return)
	deviceGetVgpuInstancesUtilizationInfo func(nvml.Device, uint64) (uint32, []nvml.VgpuInstanceUtilization, nvml.Return)
	vgpuInstanceGetVMID                   func(uint32) (string, uint32, nvml.Return)
	vgpuInstanceGetUUID                   func(uint32) (string, nvml.Return)
	vgpuInstanceGetMdevUUID               func(uint32) (string, nvml.Return)
	vgpuInstanceGetType                   func(uint32) (uint32, nvml.Return)
	vgpuInstanceGetFbUsage                func(uint32) (uint64, nvml.Return)
	vgpuInstanceGetLicenseInfo            func(uint32) (nvml.VgpuLicenseInfo, nvml.Return)
	vgpuTypeGetName                       func(uint32) (string, nvml.Return)
	vgpuTypeGetFramebufferSize            func(uint32) (uint64, nvml.Return)
	vgpuTypeGetMaxInstances               func(nvml.Device, uint32) (uint32, nvml.Return)
	// lookupSymbol probes whether the driver library exports a symbol. A
	// getter whose export is missing entirely does NOT answer with a polite
	// FUNCTION_NOT_FOUND return: the lazily bound call crashes the process
	// (observed live on driver 590 with the v2 remapped-rows entry point),
	// so maybe-absent direct getters must be probed before the first call.
	lookupSymbol func(string) error
}

func realNVML() nvmlAPI {
	return nvmlAPI{
		init:          nvml.Init,
		shutdown:      nvml.Shutdown,
		deviceCount:   nvml.DeviceGetCount,
		deviceByIndex: nvml.DeviceGetHandleByIndex,
		driverVersion: nvml.SystemGetDriverVersion,
		// deliberately the unversioned entry point: the _v2 variant asks
		// libcuda and fails without it, while this one falls back to the
		// driver's known supported version. The utility-only container
		// capability (the documented deployment) injects no libcuda.
		cudaDriverVersion:                 nvml.SystemGetCudaDriverVersion,
		processName:                       nvml.SystemGetProcessName,
		validateInforom:                   nvml.DeviceValidateInforom,
		deviceGetGpuUptimeV1:              nvml.DeviceGetGpuUptimeV1,
		deviceGetTemperatureV:             nvml.DeviceGetTemperatureV,
		deviceGetFanSpeedRPM:              nvml.DeviceGetFanSpeedRPM,
		deviceGetProcessesUtilizationInfo: nvml.DeviceGetProcessesUtilizationInfo,
		gpmSampleAlloc:                    nvml.GpmSampleAlloc,
		gpmSampleFree:                     nvml.GpmSampleFree,
		gpmSampleGet:                      nvml.GpmSampleGet,
		gpmMigSampleGet:                   nvml.GpmMigSampleGet,
		gpmMetricsGet:                     nvml.GpmMetricsGet,
		eventSetCreate:                    nvml.EventSetCreate,
		lookupSymbol:                      func(name string) error { return nvml.Extensions().LookupSymbol(name) },

		deviceGetActiveVgpus:                  nvml.DeviceGetActiveVgpus,
		deviceGetVgpuUtilization:              nvml.DeviceGetVgpuUtilization,
		deviceGetVgpuInstancesUtilizationInfo: nvml.DeviceGetVgpuInstancesUtilizationInfo,
		vgpuInstanceGetVMID:                   nvml.VgpuInstanceGetVmID,
		vgpuInstanceGetUUID:                   nvml.VgpuInstanceGetUUID,
		vgpuInstanceGetMdevUUID:               nvml.VgpuInstanceGetMdevUUID,
		vgpuInstanceGetType:                   nvml.VgpuInstanceGetType,
		vgpuInstanceGetFbUsage:                nvml.VgpuInstanceGetFbUsage,
		vgpuInstanceGetLicenseInfo:            nvml.VgpuInstanceGetLicenseInfo,
		vgpuTypeGetName:                       nvml.VgpuTypeGetName,
		vgpuTypeGetFramebufferSize:            nvml.VgpuTypeGetFramebufferSize,
		vgpuTypeGetMaxInstances:               nvml.VgpuTypeGetMaxInstances,
	}
}

// Backend collects GPU metrics directly from libnvidia-ml. NVML stays
// initialized across collections; after a lifecycle-class failure (GPU lost,
// driver reloaded) the next collection re-initializes from scratch.
type Backend struct {
	api         nvmlAPI
	mu          sync.Mutex
	initialized bool
	permLogged  bool
	// lastCUDAVersion retains the most recent successfully read CUDA version
	// so a transient per-cycle failure does not flap the gpu_info series to
	// an empty cuda_version label. Guarded by mu like the rest of the cycle
	// state.
	lastCUDAVersion string
	// extrasWarned makes a persistent extras failure visible exactly once
	// per family, mirroring permLogged.
	extrasWarned map[string]bool
	// devValues is a per-cycle scratch map reused across collections under mu
	// so hot-path scrapes do not re-allocate the per-device value map every cycle.
	devValues map[nvidiasmi.QField]string
	// pciBusIDCache holds static per-UUID PCI bus IDs for Linux sysfs runtime
	// PM reads during the current NVML generation, cleared in markLost().
	pciBusIDCache map[string]string
	// vgpuTypes holds what the driver reports about each vGPU type on each
	// hypervisor host GPU. It is fixed for the NVML generation, so it is read
	// once and cleared in markLost().
	vgpuTypes map[vgpuTypeKey]vgpuTypeInfo
	// avail is the guarded-export snapshot for the current NVML generation.
	// It is replaced wholesale on re-initialization rather than mutated, and
	// read atomically because the XID watcher reads it without holding mu.
	avail atomic.Pointer[availability]
	// gpm retains one activity sample per GPU instance across cycles, so
	// utilization can be computed over the inter-collection window. Guarded
	// by mu like the rest of the cycle state; every sample is freed before
	// any NVML shutdown.
	gpm map[string]*gpmState
	// now is the clock, injectable so the GPM window guards are testable.
	// Set once at construction, immutable afterwards (the XID watcher reads
	// it without the cycle lock).
	now func() time.Time
	// lifecycleMu is the barrier between NVML shutdown and the XID
	// watcher's in-flight driver calls: the watcher holds it shared around
	// every NVML operation, shutdown takes it exclusively (bounded, so a
	// wedged watcher call cannot hang a collection forever). Lock ordering:
	// mu before lifecycleMu, never the reverse.
	lifecycleMu sync.RWMutex
	// generation counts successful NVML initializations and genLive tells
	// whether the current generation is usable. Atomics: the watcher reads
	// them without the cycle lock, and shutdown must be able to flip
	// genLive even when the exclusive lifecycle lock cannot be acquired.
	generation atomic.Uint64
	genLive    atomic.Bool
	// xids accumulates the XID error events observed by the watcher. It
	// has its own lock and is read at scrape time, outside the snapshot
	// pipeline.
	xids              xidAccumulator
	xidWatcherEnabled atomic.Bool
	logger            *slog.Logger
}

// New dlopens and initializes NVML. Failure here is a startup error: the
// library or driver is absent or unusable.
func New(logger *slog.Logger) (*Backend, error) {
	return newWithAPI(realNVML(), logger)
}

func newWithAPI(api nvmlAPI, logger *slog.Logger) (*Backend, error) {
	backend := &Backend{api: api, now: time.Now, logger: logger}
	if ret := backend.api.init(); ret != nvml.SUCCESS {
		return nil, fmt.Errorf("failed to initialize NVML: %s", retString(ret))
	}

	backend.initialized = true
	backend.generation.Store(1)
	backend.genLive.Store(true)
	backend.refreshAvailability()

	// uuid labels every per-GPU series, so an absent one does not degrade a
	// single field: it gives every GPU the same identity and collapses their
	// series into one. There is nothing to serve in that state, so refuse to
	// start rather than publish a corrupt scrape.
	if !backend.avail.Load().has("nvmlDeviceGetUUID") {
		_ = backend.api.shutdown()

		return nil, errors.New("driver library does not export nvmlDeviceGetUUID, " +
			"which every GPU metric is labeled by")
	}

	return backend, nil
}

// DriverVersion reports the installed driver version, used to pick the
// driver-appropriate field spellings during resolution.
func (b *Backend) DriverVersion() string {
	if !b.avail.Load().has("nvmlSystemGetDriverVersion") {
		return ""
	}

	version, ret := b.api.driverVersion()
	if ret != nvml.SUCCESS {
		return ""
	}

	return version
}

// Close shuts NVML down, best-effort: when a collection is stuck inside the
// driver and holds the lock, shutdown is skipped rather than hanging process
// exit behind an unkillable driver call (process exit is the ultimate
// cleanup).
func (b *Backend) Close() {
	if !b.mu.TryLock() {
		b.logger.Warn("skipping NVML shutdown: a collection is still holding the driver")

		return
	}
	defer b.mu.Unlock()

	if !b.initialized {
		return
	}

	b.freeGPMSamples()
	clear(b.pciBusIDCache)
	clear(b.vgpuTypes)

	b.initialized = false
	b.genLive.Store(false)
	b.xidWatcherEnabled.Store(false)

	if !b.tryLifecycleLock() {
		b.logger.Warn("skipping NVML shutdown: the XID watcher is stuck inside the driver")

		return
	}
	defer b.lifecycleMu.Unlock()

	_ = b.api.shutdown()
}

// lifecycleErrors are NVML returns that mean the driver/GPU state is gone,
// not that a field is unavailable: the collection fails (never rendering a
// healthy scrape with missing series) and the next cycle re-initializes.
// Verified empirically that these cannot be provoked in software on a healthy
// box (the kernel blocks device removal while a client holds it), so this
// path is covered by mock tests, not captures.
func isLifecycleError(ret nvml.Return) bool {
	//nolint:exhaustive // every other return is by definition not lifecycle-class
	switch ret {
	case nvml.ERROR_GPU_IS_LOST, nvml.ERROR_UNINITIALIZED, nvml.ERROR_DRIVER_NOT_LOADED,
		nvml.ERROR_LIB_RM_VERSION_MISMATCH, nvml.ERROR_GPU_NOT_FOUND:
		return true
	default:
		return false
	}
}

// tok maps a non-success NVML return to the token nvidia-smi prints for it.
// The NOT_SUPPORTED -> [N/A] and DEPRECATED mappings are capture-verified,
// and NOT_FOUND -> [Not Found] matches the process_name token captured when
// a container's /proc lacks the host PID. The rest were not observable on
// the test hardware (device-deny surfaces as ERROR_UNKNOWN at init, not per
// field). For numeric fields all tokens parse as absent in the shared
// transform layer, while for string labels like process_name the exact token
// matters.
func tok(ret nvml.Return) string {
	//nolint:exhaustive // every unclassified return renders as the unknown token
	switch ret {
	case nvml.ERROR_NOT_SUPPORTED:
		return tokenNotAvailable
	case nvml.ERROR_NO_PERMISSION:
		return tokenNoPermission
	case nvml.ERROR_NOT_FOUND:
		return tokenNotFound
	case nvml.ERROR_DEPRECATED:
		return tokenDeprecated
	case nvml.ERROR_FUNCTION_NOT_FOUND:
		return tokenFunctionNotFound
	default:
		return tokenUnknownError
	}
}

// QueryFunc builds the collection function for the collect package. The
// returned code is the NVML return code of the collection (0 on success,
// -1 when no NVML code applies: an abandoned or rejected cycle), exported
// as nvml_return_code.
//
// An in-process driver call cannot be killed the way a subprocess can, so
// the timeout contract is weaker than exec's: when ctx expires the
// collection is abandoned (reported failed, its late result discarded) but
// the stuck call keeps its goroutine until the driver returns. The backend
// mutex makes collections after an abandoned one fail fast instead of
// piling up behind the stuck call. A FatalError surfaced by the abandoned
// goroutine after abandonment is discarded with the rest of its result;
// shutdown-on-error then fires one cycle later, when the re-detection runs.
func (b *Backend) QueryFunc(fields nvidiasmi.ResolvedFields, opts CollectOptions) collect.QueryFunc {
	plan := newPlan(fields)

	return func(ctx context.Context) (collect.Reading, int, error) {
		type outcome struct {
			reading collect.Reading
			code    int
			err     error
		}

		resultCh := make(chan outcome, 1)

		go func() {
			reading, code, err := b.collectCycle(ctx, plan, opts)
			resultCh <- outcome{reading: reading, code: code, err: err}
		}()

		select {
		case result := <-resultCh:
			return result.reading, result.code, result.err
		case <-ctx.Done():
			return collect.Reading{}, -1, fmt.Errorf("collection abandoned: %w", ctx.Err())
		}
	}
}

// collectCycle runs one full collection: the GPU table, plus the per-process
// list when enabled. One lock spans the whole cycle so its phases are
// coherent and an abandoned cycle cannot interleave with a new one. TryLock
// instead of Lock: when a previous collection is stuck inside the driver,
// subsequent scrapes must fail fast rather than queue up behind it.
func (b *Backend) collectCycle(
	ctx context.Context,
	reqs plan,
	opts CollectOptions,
) (collect.Reading, int, error) {
	if !b.mu.TryLock() {
		return collect.Reading{}, -1,
			errors.New("a previous collection is still in progress (stuck driver call?)")
	}
	defer b.mu.Unlock()

	table, code, err := b.collectTable(ctx, reqs)
	if err != nil {
		return collect.Reading{}, code, err
	}

	reading := collect.Reading{Table: table}
	utilCache := map[int]deviceUtil{}

	if opts.ComputeApps {
		reading.AppsAttempted = true

		apps, appsErr := b.collectProcesses(ctx, b.listComputeProcesses, utilCache)
		if appsErr != nil {
			reading.AppsErr = appsErr
		} else {
			reading.Apps = apps
			reading.AppsSuccess = true
		}
	}

	if opts.GraphicsApps {
		reading.GraphicsAppsAttempted = true

		apps, appsErr := b.collectProcesses(ctx, func(dev device) ([]nvml.ProcessInfo, nvml.Return) {
			return dev.GetGraphicsRunningProcesses()
		}, utilCache)
		if appsErr != nil {
			reading.GraphicsAppsErr = appsErr
		} else {
			reading.GraphicsApps = apps
			reading.GraphicsAppsSuccess = true
		}
	}

	reading.Extras = b.collectExtras(ctx, opts)

	return reading, code, nil
}

// collectTable runs one GPU collection cycle over all devices. The caller
// holds the backend lock.
//
//nolint:cyclop,funlen // one linear pass: init, count, per-device collect, assemble
func (b *Backend) collectTable(
	ctx context.Context,
	reqs plan,
) (*nvidiasmi.Table, int, error) {
	if !b.initialized {
		if ret := b.api.init(); ret != nvml.SUCCESS {
			return nil, int(ret), &collect.FatalError{
				Err: fmt.Errorf("failed to re-initialize NVML: %s", retString(ret)),
			}
		}

		b.logger.Info("re-initialized NVML after a lifecycle error")

		// the library was re-opened, and a driver can be replaced underneath a
		// running process, so the export set is re-established here rather than
		// carried over from the previous generation
		b.refreshAvailability()

		b.initialized = true
		b.generation.Add(1)
		b.genLive.Store(true)
	}

	count, ret := b.api.deviceCount()
	if ret != nvml.SUCCESS {
		return nil, int(ret), b.lifecycle(ret, errors.New("failed to count devices"))
	}

	if count == 0 {
		// distinguishable from a healthy idle machine: with the exec backend
		// nvidia-smi also fails on zero devices, and a broken container
		// device mount must not look like a successful empty scrape
		return nil, -1, errors.New("no NVML devices found")
	}

	// shared per-cycle values, collected once (not per device): the same
	// reading appears in every row, keeping rows mutually consistent
	shared := sharedValues{timestamp: time.Now().Format(timestampLayout)}

	driverVersion, ret := "", nvml.ERROR_FUNCTION_NOT_FOUND
	if b.avail.Load().has("nvmlSystemGetDriverVersion") {
		driverVersion, ret = b.api.driverVersion()
	}

	shared.driverVersion, shared.driverVersionRet = driverVersion, ret
	shared.count, shared.countRet = count, nvml.SUCCESS

	rows := make([]nvidiasmi.Row, 0, count)

	for deviceIdx := range count {
		if err := ctx.Err(); err != nil {
			return nil, -1, fmt.Errorf("collection interrupted: %w", err)
		}

		dev, ret := b.device(deviceIdx)
		if ret != nvml.SUCCESS {
			return nil, int(ret), b.lifecycle(ret, fmt.Errorf("failed to get device %d", deviceIdx))
		}

		values, err := b.collectDevice(ctx, dev, shared, reqs)
		if err != nil {
			if lifecycleErr, ok := errors.AsType[*lifecycleRetError](err); ok {
				return nil, int(lifecycleErr.ret), b.lifecycle(lifecycleErr.ret, err)
			}

			// no NVML status to report (e.g. a context interruption)
			return nil, -1, err
		}

		cells := make([]nvidiasmi.Cell, 0, len(reqs.fields))
		rowCells := make(map[nvidiasmi.QField]nvidiasmi.Cell, len(reqs.fields))

		for _, pf := range reqs.fields {
			raw, ok := values[pf.canonical]
			if !ok {
				// a catalogued field this collector version has no reading
				// for: emit the absent token so the behavior matches an
				// unsupported field instead of a hole in the table
				raw = tokenNotAvailable
			}

			cell := nvidiasmi.Cell{QField: pf.qField, RField: pf.rField, RawValue: raw}
			cells = append(cells, cell)
			rowCells[pf.qField] = cell
		}

		rows = append(rows, nvidiasmi.Row{QFieldToCells: rowCells, Cells: cells})
	}

	return &nvidiasmi.Table{Rows: rows, RFields: reqs.rFields}, 0, nil
}

// lifecycle folds a failed collection's error: lifecycle-class returns mark
// the backend for re-initialization and are wrapped as fatal for
// shutdown-on-error; anything else is a plain failed collection.
func (b *Backend) lifecycle(ret nvml.Return, err error) error {
	err = fmt.Errorf("%w: %s", err, retString(ret))

	if isLifecycleError(ret) {
		b.markLost()

		return &collect.FatalError{Err: err}
	}

	return err
}

// markLost flags the backend for re-initialization on the next cycle. The
// retained GPM samples die with the NVML generation, so they are freed
// (best-effort) before the shutdown, and the generation is declared dead
// first so the XID watcher stops touching it even when the shutdown itself
// has to be skipped behind a wedged watcher call.
func (b *Backend) markLost() {
	if !b.initialized {
		return
	}

	b.freeGPMSamples()
	clear(b.pciBusIDCache)
	clear(b.vgpuTypes)

	b.initialized = false
	b.genLive.Store(false)
	b.xidWatcherEnabled.Store(false)

	if !b.tryLifecycleLock() {
		b.logger.Warn("skipping NVML shutdown: the XID watcher is stuck inside the driver")

		return
	}
	defer b.lifecycleMu.Unlock()

	_ = b.api.shutdown()
}

// lifecycleLockDeadline bounds how long a shutdown waits for the XID watcher
// to leave the driver. The watcher's wait calls are themselves bounded to a
// second, so the deadline only fires when a driver call is genuinely wedged.
const lifecycleLockDeadline = 2 * time.Second

// tryLifecycleLock acquires the exclusive lifecycle lock, bounded: process
// health must never hang forever behind an unkillable driver call. The
// acquisition must BLOCK (in a goroutine raced against the deadline) rather
// than poll TryLock: only a pending blocking acquisition gets writer
// priority over the watcher, which holds the shared lock for the full
// duration of each bounded driver wait and releases it only momentarily
// (verified empirically: a TryLock poll virtually never lands in that gap).
func (b *Backend) tryLifecycleLock() bool {
	acquired := make(chan struct{})

	go func() {
		b.lifecycleMu.Lock()
		close(acquired)
	}()

	select {
	case <-acquired:
		return true
	case <-time.After(lifecycleLockDeadline):
		// the pending acquisition will land eventually (when the wedged
		// call returns); it must release immediately then, or the watcher
		// would starve forever afterwards
		go func() {
			<-acquired
			b.lifecycleMu.Unlock()
		}()

		return false
	}
}

// tryRecover is the watcher's scrape-independent recovery path: when event
// registration fails because the driver generation died, waiting for a
// scrape to re-initialize NVML would leave event collection deaf on an idle
// exporter. It funnels through the same state transitions as a collection
// cycle, best-effort: when a cycle holds the lock, that cycle handles the
// recovery anyway.
func (b *Backend) tryRecover() {
	if !b.mu.TryLock() {
		return
	}
	defer b.mu.Unlock()

	if b.initialized {
		// the generation died without the cycle path noticing yet
		b.markLost()
	}

	if ret := b.api.init(); ret != nvml.SUCCESS {
		return
	}

	b.logger.Info("re-initialized NVML after a lifecycle error (event watcher recovery)")

	b.refreshAvailability()

	b.initialized = true
	b.generation.Add(1)
	b.genLive.Store(true)
}

// lifecycleRetError carries a lifecycle-class return code out of a device
// collection pass.
type lifecycleRetError struct {
	ret nvml.Return
}

func (e *lifecycleRetError) Error() string {
	return "device collection hit a lifecycle error: " + retString(e.ret)
}

// sharedValues are once-per-cycle readings injected into every device row.
type sharedValues struct {
	timestamp        string
	driverVersion    string
	driverVersionRet nvml.Return
	count            int
	countRet         nvml.Return
}

type plannedField struct {
	qField    nvidiasmi.QField
	canonical nvidiasmi.QField
	rField    nvidiasmi.RField
}

type fieldValueEntry struct {
	field    nvidiasmi.QField
	id       uint32
	scopeID  uint32
	bare     bool
	optional bool
	format   func(v float64) string
}

// plan is the immutable collection plan built once in QueryFunc: which
// canonical fields were requested (so unrequested NVML getters are not called),
// the pre-resolved row assembly metadata, and the pre-filtered GetFieldValues
// and ECC counter batches.
type plan struct {
	requested         map[nvidiasmi.QField]bool
	fields            []plannedField
	rFields           []nvidiasmi.RField
	fieldValueEntries []fieldValueEntry
	eccCounters       []eccCounterSpec
	eccTotals         []eccTotalSpec
}

func newPlan(fields nvidiasmi.ResolvedFields) plan {
	requested := make(map[nvidiasmi.QField]bool, len(fields.Query))
	planned := make([]plannedField, len(fields.Query))
	rFields := make([]nvidiasmi.RField, len(fields.Query))

	for i, qField := range fields.Query {
		canonical := canonicalQField(qField)
		rField := fields.Returned[qField]
		requested[canonical] = true
		planned[i] = plannedField{qField: qField, canonical: canonical, rField: rField}
		rFields[i] = rField
	}

	wantedFVs := make([]fieldValueEntry, 0, len(allFieldValueEntries))
	for _, entry := range allFieldValueEntries {
		if requested[entry.field] {
			wantedFVs = append(wantedFVs, entry)
		}
	}

	eccCounters, eccTotals := buildRequestedECCSpecs(requested)

	return plan{
		requested:         requested,
		fields:            planned,
		rFields:           rFields,
		fieldValueEntries: wantedFVs,
		eccCounters:       eccCounters,
		eccTotals:         eccTotals,
	}
}

// want reports whether any of the given fields was requested.
func (reqs plan) want(fields ...nvidiasmi.QField) bool {
	for _, f := range fields {
		if reqs.requested[f] {
			return true
		}
	}

	return false
}

// devCollector accumulates one device's readings and remembers the first
// lifecycle-class return and any permission-denied fields it sees.
type devCollector struct {
	values map[nvidiasmi.QField]string
	fatal  *nvml.Return
	denied []nvidiasmi.QField
}

// classify tracks a non-success return's collection-level consequences.
func (c *devCollector) classify(field nvidiasmi.QField, ret nvml.Return) {
	if isLifecycleError(ret) && c.fatal == nil {
		c.fatal = &ret
	}

	if ret == nvml.ERROR_NO_PERMISSION {
		c.denied = append(c.denied, field)
	}
}

// set records a field: the formatted value when the call succeeded, the
// error token otherwise. A nil format function records the absent token, so
// a decode gap can never panic the collector.
func (c *devCollector) set(field nvidiasmi.QField, ret nvml.Return, format func() string) {
	if ret == nvml.SUCCESS && format != nil {
		c.values[field] = format()

		return
	}

	if ret == nvml.SUCCESS {
		c.values[field] = tokenNotAvailable

		return
	}

	c.classify(field, ret)

	c.values[field] = tok(ret)
}

// setBare is set with the bracket-less N/A absence token (fabric.* and
// temperature.memory print bare N/A, capture-verified).
func (c *devCollector) setBare(field nvidiasmi.QField, ret nvml.Return, format func() string) {
	if ret == nvml.SUCCESS && format != nil {
		c.values[field] = format()

		return
	}

	c.classify(field, ret)

	c.values[field] = tokenBareNotAvailable
}

// clock-event reason bits (stable NVML ABI values).
const (
	reasonGpuIdle          uint64 = 0x1
	reasonAppClocksSetting uint64 = 0x2
	reasonSwPowerCap       uint64 = 0x4
	reasonHwSlowdown       uint64 = 0x8
	reasonSyncBoost        uint64 = 0x10
	reasonSwThermal        uint64 = 0x20
	reasonHwThermal        uint64 = 0x40
	reasonHwPowerBrake     uint64 = 0x80
	reasonBoardLimit       uint64 = 0x200
	reasonReliability      uint64 = 0x400
)

// edppMultiplierFieldID is NVML_FI_DEV_EDPP_MULTIPLIER, not yet exposed as a
// go-nvml constant. Trace-verified: nvidia-smi queries this field ID for
// edpp_multiplier.
const (
	edppMultiplierFieldID = 274
	// gpuTempFieldID is the sub-degree (double) GPU temperature field ID added
	// in R620 (checked against nvidia-smi 620.70.06). Older drivers fall back to GetTemperature.
	gpuTempFieldID = 308
)

// collectDevice produces the raw cell strings for one device, exactly as
// nvidia-smi would print them, calling only the getters the plan requires.
//
//nolint:funlen,maintidx,cyclop,gocognit,gocyclo,goconst // deliberately one linear pass mirroring the catalog order
func (b *Backend) collectDevice(
	ctx context.Context,
	dev device,
	shared sharedValues,
	reqs plan,
) (map[nvidiasmi.QField]string, error) {
	if b.devValues == nil {
		b.devValues = make(map[nvidiasmi.QField]string, len(fieldOrder))
	} else {
		clear(b.devValues)
	}

	coll := &devCollector{values: b.devValues}

	coll.values["timestamp"] = shared.timestamp
	coll.set("driver_version", shared.driverVersionRet, func() string { return shared.driverVersion })
	coll.set("count", shared.countRet, func() string { return strconv.Itoa(shared.count) })

	if reqs.want("name") {
		name, ret := dev.GetName()
		coll.set("name", ret, func() string { return name })
	}

	if reqs.want("serial") {
		serial, ret := dev.GetSerial()
		coll.set("serial", ret, func() string { return serial })
	}

	if reqs.want("uuid") {
		uuid, ret := dev.GetUUID()
		coll.set("uuid", ret, func() string { return uuid })
	}

	if reqs.want("index") {
		index, ret := dev.GetIndex()
		coll.set("index", ret, func() string { return strconv.Itoa(index) })
	}

	if reqs.want("pci.bus_id", "pci.domain", "pci.bus", "pci.device", "pci.device_id", "pci.sub_device_id") {
		pci, ret := dev.GetPciInfo()
		coll.set("pci.bus_id", ret, func() string { return i8str(pci.BusId[:]) })
		coll.set("pci.domain", ret, func() string { return fmt.Sprintf("0x%04X", pci.Domain) })
		coll.set("pci.bus", ret, func() string { return fmt.Sprintf("0x%02X", pci.Bus) })
		coll.set("pci.device", ret, func() string { return fmt.Sprintf("0x%02X", pci.Device) })
		coll.set("pci.device_id", ret, func() string { return fmt.Sprintf("0x%08X", pci.PciDeviceId) })
		coll.set("pci.sub_device_id", ret, func() string { return fmt.Sprintf("0x%X", pci.PciSubSystemId) })
	}

	if reqs.want("pci.baseClass", "pci.subClass") {
		pciExt, ret := dev.GetPciInfoExt()
		coll.set("pci.baseClass", ret, func() string { return fmt.Sprintf("0x%X", pciExt.BaseClass) })
		coll.set("pci.subClass", ret, func() string { return fmt.Sprintf("0x%X", pciExt.SubClass) })
	}

	if reqs.want("pcie.link.gen.current", "pcie.link.gen.gpucurrent") {
		gen, ret := dev.GetCurrPcieLinkGeneration()
		coll.set("pcie.link.gen.current", ret, func() string { return strconv.Itoa(gen) })
		coll.set("pcie.link.gen.gpucurrent", ret, func() string { return strconv.Itoa(gen) })
	}

	if reqs.want("pcie.link.gen.max") {
		maxGen, ret := dev.GetMaxPcieLinkGeneration()
		coll.set("pcie.link.gen.max", ret, func() string { return strconv.Itoa(maxGen) })
	}

	if reqs.want("pcie.link.gen.gpumax") {
		gpuMaxGen, ret := dev.GetGpuMaxPcieLinkGeneration()
		coll.set("pcie.link.gen.gpumax", ret, func() string { return strconv.Itoa(gpuMaxGen) })
	}

	if reqs.want("pcie.link.width.current") {
		width, ret := dev.GetCurrPcieLinkWidth()
		coll.set("pcie.link.width.current", ret, func() string { return strconv.Itoa(width) })
	}

	if reqs.want("pcie.link.width.max") {
		maxWidth, ret := dev.GetMaxPcieLinkWidth()
		coll.set("pcie.link.width.max", ret, func() string { return strconv.Itoa(maxWidth) })
	}

	if reqs.want("display_mode", "display_attached") {
		dispMode, ret := dev.GetDisplayMode()
		coll.set("display_mode", ret, func() string { return onOff(dispMode == nvml.FEATURE_ENABLED) })
		coll.set("display_attached", ret, func() string { return yesNo(dispMode == nvml.FEATURE_ENABLED) })
	}

	if reqs.want("display_active") {
		dispActive, ret := dev.GetDisplayActive()
		coll.set("display_active", ret, func() string { return onOff(dispActive == nvml.FEATURE_ENABLED) })
	}

	if reqs.want("persistence_mode") {
		persistence, ret := dev.GetPersistenceMode()
		coll.set("persistence_mode", ret, func() string { return onOff(persistence == nvml.FEATURE_ENABLED) })
	}

	if reqs.want("addressing_mode") {
		addrMode, ret := dev.GetAddressingMode()
		coll.set("addressing_mode", ret, func() string { return addressingModeStr(addrMode.Value) })
	}

	if reqs.want("accounting.mode") {
		accMode, ret := dev.GetAccountingMode()
		coll.set("accounting.mode", ret, func() string { return onOff(accMode == nvml.FEATURE_ENABLED) })
	}

	if reqs.want("accounting.buffer_size") {
		accBuf, ret := dev.GetAccountingBufferSize()
		coll.set("accounting.buffer_size", ret, func() string { return strconv.Itoa(accBuf) })
	}

	if reqs.want("driver_model.current", "driver_model.pending") {
		dmCur, dmPend, ret := dev.GetDriverModel()
		coll.set("driver_model.current", ret, func() string { return driverModelStr(int32(dmCur)) })
		coll.set("driver_model.pending", ret, func() string { return driverModelStr(int32(dmPend)) })
	}

	if reqs.want("vbios_version") {
		vbios, ret := dev.GetVbiosVersion()
		coll.set("vbios_version", ret, func() string { return vbios })
	}

	if reqs.want("inforom.img") {
		img, ret := dev.GetInforomImageVersion()
		coll.set("inforom.img", ret, func() string { return img })
	}

	if reqs.want("inforom.oem") {
		oem, ret := dev.GetInforomVersion(nvml.INFOROM_OEM)
		coll.set("inforom.oem", ret, func() string { return oem })
	}

	if reqs.want("inforom.ecc") {
		eccVer, ret := dev.GetInforomVersion(nvml.INFOROM_ECC)
		coll.set("inforom.ecc", ret, func() string { return eccVer })
	}

	if reqs.want("inforom.pwr") {
		pwr, ret := dev.GetInforomVersion(nvml.INFOROM_POWER)
		coll.set("inforom.pwr", ret, func() string { return pwr })
	}

	if reqs.want("inforom.checksum_validation") {
		ret := nvml.ERROR_FUNCTION_NOT_FOUND
		if b.avail.Load().has("nvmlDeviceValidateInforom") {
			ret = b.api.validateInforom(dev.raw())
		}

		if ret == nvml.ERROR_CORRUPTED_INFOROM {
			coll.values["inforom.checksum_validation"] = "invalid"
		} else {
			coll.setBare("inforom.checksum_validation", ret, func() string { return "valid" })
		}
	}

	if reqs.want("gom.current", "gom.pending") {
		gomCur, gomPend, ret := dev.GetGpuOperationMode()
		coll.set("gom.current", ret, func() string { return gomStr(int32(gomCur)) })
		coll.set("gom.pending", ret, func() string { return gomStr(int32(gomPend)) })
	}

	if reqs.want("fan.speed") {
		fan, ret := dev.GetFanSpeed()
		coll.set("fan.speed", ret, func() string { return pct(fan) })
	}

	if reqs.want("pstate") {
		pstate, ret := dev.GetPerformanceState()
		coll.set("pstate", ret, func() string { return fmt.Sprintf("P%d", pstate) })
	}

	reasonBits := map[nvidiasmi.QField]uint64{
		"clocks_event_reasons.gpu_idle":                    reasonGpuIdle,
		"clocks_event_reasons.applications_clocks_setting": reasonAppClocksSetting,
		"clocks_event_reasons.sw_power_cap":                reasonSwPowerCap,
		"clocks_event_reasons.hw_slowdown":                 reasonHwSlowdown,
		"clocks_event_reasons.sync_boost":                  reasonSyncBoost,
		"clocks_event_reasons.sw_thermal_slowdown":         reasonSwThermal,
		"clocks_event_reasons.hw_thermal_slowdown":         reasonHwThermal,
		"clocks_event_reasons.hw_power_brake_slowdown":     reasonHwPowerBrake,
		"clocks_event_reasons.board_limit":                 reasonBoardLimit,
		"clocks_event_reasons.reliability":                 reasonReliability,
	}

	wantReason := false

	for field := range reasonBits {
		if reqs.want(field) {
			wantReason = true

			break
		}
	}

	var (
		supported uint64
		suppRet   nvml.Return
		active    uint64
		ret       nvml.Return
	)

	if wantReason || reqs.want("clocks_event_reasons.supported") {
		supported, suppRet = dev.GetSupportedClocksEventReasons()
		if suppRet == nvml.ERROR_FUNCTION_NOT_FOUND {
			supported, suppRet = dev.GetSupportedClocksThrottleReasons()
		}

		if reqs.want("clocks_event_reasons.supported") {
			coll.set("clocks_event_reasons.supported", suppRet,
				func() string { return fmt.Sprintf("0x%016X", supported) })
		}
	}

	if (wantReason && suppRet == nvml.SUCCESS) || reqs.want("clocks_event_reasons.active") {
		active, ret = dev.GetCurrentClocksEventReasons()
		if ret == nvml.ERROR_FUNCTION_NOT_FOUND {
			active, ret = dev.GetCurrentClocksThrottleReasons()
		}

		if reqs.want("clocks_event_reasons.active") {
			coll.set("clocks_event_reasons.active", ret, func() string { return fmt.Sprintf("0x%016X", active) })
		}
	}

	if wantReason {
		for field, bit := range reasonBits {
			if !reqs.want(field) {
				// keep the permission diagnostics limited to requested fields
				continue
			}

			switch {
			case suppRet != nvml.SUCCESS:
				coll.set(field, suppRet, nil)
			case ret != nvml.SUCCESS:
				coll.set(field, ret, nil)
			case supported&bit == 0:
				coll.set(field, nvml.ERROR_NOT_SUPPORTED, nil)
			default:
				coll.set(field, nvml.SUCCESS, func() string { return activeNotActive(active, bit) })
			}
		}
	}

	b.collectFieldValues(dev, coll, reqs)

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("device collection interrupted: %w", err)
	}

	if reqs.want("memory.total", "memory.reserved", "memory.used", "memory.free") {
		mem, ret := dev.GetMemoryInfo_v2()
		coll.set("memory.reserved", ret, func() string { return mib(mem.Reserved) })

		if ret == nvml.ERROR_FUNCTION_NOT_FOUND {
			var v1 nvml.Memory

			v1, ret = dev.GetMemoryInfo()
			mem.Total, mem.Used, mem.Free = v1.Total, v1.Used, v1.Free
		}

		coll.set("memory.total", ret, func() string { return mib(mem.Total) })
		coll.set("memory.used", ret, func() string { return mib(mem.Used) })
		coll.set("memory.free", ret, func() string { return mib(mem.Free) })
	}

	if reqs.want("compute_mode") {
		cm, ret := dev.GetComputeMode()
		coll.set("compute_mode", ret, func() string { return computeModeStr(int32(cm)) })
	}

	if reqs.want("compute_cap") {
		major, minor, ret := dev.GetCudaComputeCapability()
		coll.set("compute_cap", ret, func() string { return fmt.Sprintf("%d.%d", major, minor) })
	}

	if reqs.want("utilization.gpu", "utilization.memory") {
		util, ret := dev.GetUtilizationRates()
		coll.set("utilization.gpu", ret, func() string { return pct(util.Gpu) })
		coll.set("utilization.memory", ret, func() string { return pct(util.Memory) })
	}

	if reqs.want("utilization.encoder") {
		encUtil, _, ret := dev.GetEncoderUtilization()
		coll.set("utilization.encoder", ret, func() string { return pct(encUtil) })
	}

	if reqs.want("utilization.decoder") {
		decUtil, _, ret := dev.GetDecoderUtilization()
		coll.set("utilization.decoder", ret, func() string { return pct(decUtil) })
	}

	if reqs.want("utilization.jpeg") {
		jpgUtil, _, ret := dev.GetJpgUtilization()
		coll.set("utilization.jpeg", ret, func() string { return pct(jpgUtil) })
	}

	if reqs.want("utilization.ofa") {
		ofaUtil, _, ret := dev.GetOfaUtilization()
		coll.set("utilization.ofa", ret, func() string { return pct(ofaUtil) })
	}

	if reqs.want("encoder.stats.sessionCount", "encoder.stats.averageFps", "encoder.stats.averageLatency") {
		sessions, fps, latency, ret := dev.GetEncoderStats()
		coll.set("encoder.stats.sessionCount", ret, func() string { return strconv.Itoa(sessions) })
		coll.set("encoder.stats.averageFps", ret, func() string { return strconv.FormatUint(uint64(fps), 10) })
		coll.set("encoder.stats.averageLatency", ret, func() string { return strconv.FormatUint(uint64(latency), 10) })
	}

	if reqs.want("dramEncryption.mode.current", "dramEncryption.mode.pending") {
		dramCur, dramPend, ret := dev.GetDramEncryptionMode()
		coll.set("dramEncryption.mode.current", ret, func() string { return onOff(dramCur.EncryptionState != 0) })
		coll.set("dramEncryption.mode.pending", ret, func() string { return onOff(dramPend.EncryptionState != 0) })
	}

	if reqs.want("ecc.mode.current", "ecc.mode.pending") {
		eccCur, eccPend, ret := dev.GetEccMode()
		coll.set("ecc.mode.current", ret, func() string { return onOff(eccCur == nvml.FEATURE_ENABLED) })
		coll.set("ecc.mode.pending", ret, func() string { return onOff(eccPend == nvml.FEATURE_ENABLED) })
	}

	collectEccCounters(dev, coll, reqs)
	collectSramEcc(dev, coll, reqs)

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("device collection interrupted: %w", err)
	}

	if reqs.want("retired_pages.single_bit_ecc.count") {
		sbePages, ret := dev.GetRetiredPages(nvml.PAGE_RETIREMENT_CAUSE_MULTIPLE_SINGLE_BIT_ECC_ERRORS)
		coll.set("retired_pages.single_bit_ecc.count", ret, func() string { return strconv.Itoa(len(sbePages)) })
	}

	if reqs.want("retired_pages.double_bit.count") {
		dbePages, ret := dev.GetRetiredPages(nvml.PAGE_RETIREMENT_CAUSE_DOUBLE_BIT_ECC_ERROR)
		coll.set("retired_pages.double_bit.count", ret, func() string { return strconv.Itoa(len(dbePages)) })
	}

	if reqs.want("retired_pages.pending") {
		retiredPending, ret := dev.GetRetiredPagesPendingStatus()
		coll.set("retired_pages.pending", ret, func() string { return yesNo(retiredPending == nvml.FEATURE_ENABLED) })
	}

	if reqs.want("remapped_rows.correctable_inactive", "remapped_rows.uncorrectable_inactive") {
		// only the inactive counts come from the v2 call: the four classic
		// fields stay on the unversioned call, so drivers without the v2
		// entry point keep serving them (the inactive series just stay
		// absent there). guardedDevice checks the availability snapshot before
		// entering cgo, returning ERROR_FUNCTION_NOT_FOUND when the export is
		// absent.
		info, ret := dev.GetRemappedRows_v2()

		coll.set("remapped_rows.correctable_inactive", ret,
			func() string { return strconv.FormatUint(uint64(info.CorrInactiveRemaps), 10) })
		coll.set("remapped_rows.uncorrectable_inactive", ret,
			func() string { return strconv.FormatUint(uint64(info.UncInactiveRemaps), 10) })
	}

	if reqs.want("remapped_rows.correctable", "remapped_rows.uncorrectable",
		"remapped_rows.pending", "remapped_rows.failure") {
		corrRows, uncRows, isPending, failed, ret := dev.GetRemappedRows()
		coll.set("remapped_rows.correctable", ret, func() string { return strconv.Itoa(corrRows) })
		coll.set("remapped_rows.uncorrectable", ret, func() string { return strconv.Itoa(uncRows) })
		coll.set("remapped_rows.pending", ret, func() string { return yesNo(isPending) })
		coll.set("remapped_rows.failure", ret, func() string { return yesNo(failed) })
	}

	if reqs.want("remapped_rows.histogram.max", "remapped_rows.histogram.high",
		"remapped_rows.histogram.partial", "remapped_rows.histogram.low", "remapped_rows.histogram.none") {
		hist, ret := dev.GetRowRemapperHistogram()
		coll.set("remapped_rows.histogram.max", ret, func() string { return strconv.FormatUint(uint64(hist.Max), 10) })
		coll.set(
			"remapped_rows.histogram.high",
			ret,
			func() string { return strconv.FormatUint(uint64(hist.High), 10) },
		)
		coll.set("remapped_rows.histogram.partial", ret,
			func() string { return strconv.FormatUint(uint64(hist.Partial), 10) })
		coll.set("remapped_rows.histogram.low", ret, func() string { return strconv.FormatUint(uint64(hist.Low), 10) })
		coll.set(
			"remapped_rows.histogram.none",
			ret,
			func() string { return strconv.FormatUint(uint64(hist.None), 10) },
		)
	}

	if reqs.want(gpuTemperatureField) {
		if _, ok := coll.values[gpuTemperatureField]; !ok {
			temp, ret := dev.GetTemperature(nvml.TEMPERATURE_GPU)
			coll.set(gpuTemperatureField, ret, func() string { return strconv.FormatUint(uint64(temp), 10) })
		}
	}

	if reqs.want("temperature.gpu.tlimit") {
		margin, ret := dev.GetMarginTemperature()
		coll.set("temperature.gpu.tlimit", ret, func() string {
			return strconv.FormatInt(int64(margin.MarginTemperature), 10)
		})
	}

	if reqs.want("temperature.gpu_max") {
		var temp int32

		ret := nvml.ERROR_FUNCTION_NOT_FOUND
		if b.avail.Load().has("nvmlDeviceGetTemperatureV") {
			temp, ret = b.api.deviceGetTemperatureV(dev.raw(), nvml.TEMPERATURE_GPU_MAX)
		}

		coll.set("temperature.gpu_max", ret, func() string { return strconv.FormatInt(int64(temp), 10) })
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("device collection interrupted: %w", err)
	}

	if reqs.want("power.management") {
		pmMode, ret := dev.GetPowerManagementMode()
		coll.set("power.management", ret, func() string { return onOff(pmMode == nvml.FEATURE_ENABLED) })
	}

	if reqs.want("power.draw") {
		powerUsage, ret := dev.GetPowerUsage()
		coll.set("power.draw", ret, func() string { return milliwatts(powerUsage) })
	}

	if reqs.want("power.limit") {
		limit, ret := dev.GetPowerManagementLimit()
		coll.set("power.limit", ret, func() string { return milliwatts(limit) })
	}

	if reqs.want("enforced.power.limit") {
		enforced, ret := dev.GetEnforcedPowerLimit()
		coll.set("enforced.power.limit", ret, func() string { return milliwatts(enforced) })
	}

	if reqs.want("power.default_limit") {
		defLimit, ret := dev.GetPowerManagementDefaultLimit()
		coll.set("power.default_limit", ret, func() string { return milliwatts(defLimit) })
	}

	if reqs.want("power.min_limit", "power.max_limit") {
		minLimit, maxLimit, ret := dev.GetPowerManagementLimitConstraints()
		coll.set("power.min_limit", ret, func() string { return milliwatts(minLimit) })
		coll.set("power.max_limit", ret, func() string { return milliwatts(maxLimit) })
	}

	for field, clockType := range map[nvidiasmi.QField]nvml.ClockType{
		"clocks.current.graphics": nvml.CLOCK_GRAPHICS,
		"clocks.current.sm":       nvml.CLOCK_SM,
		"clocks.current.memory":   nvml.CLOCK_MEM,
		"clocks.current.video":    nvml.CLOCK_VIDEO,
	} {
		if !reqs.want(field) {
			continue
		}

		clock, cret := dev.GetClockInfo(clockType)
		coll.set(field, cret, func() string { return mhz(clock) })
	}

	for field, clockType := range map[nvidiasmi.QField]nvml.ClockType{
		"clocks.applications.graphics": nvml.CLOCK_GRAPHICS,
		"clocks.applications.memory":   nvml.CLOCK_MEM,
	} {
		if !reqs.want(field) {
			continue
		}

		clock, cret := dev.GetApplicationsClock(clockType)
		coll.set(field, cret, func() string { return mhz(clock) })
	}

	for field, clockType := range map[nvidiasmi.QField]nvml.ClockType{
		"clocks.default_applications.graphics": nvml.CLOCK_GRAPHICS,
		"clocks.default_applications.memory":   nvml.CLOCK_MEM,
	} {
		if !reqs.want(field) {
			continue
		}

		clock, cret := dev.GetDefaultApplicationsClock(clockType)
		coll.set(field, cret, func() string { return mhz(clock) })
	}

	for field, clockType := range map[nvidiasmi.QField]nvml.ClockType{
		"clocks.max.graphics": nvml.CLOCK_GRAPHICS,
		"clocks.max.sm":       nvml.CLOCK_SM,
		"clocks.max.memory":   nvml.CLOCK_MEM,
	} {
		if !reqs.want(field) {
			continue
		}

		clock, cret := dev.GetMaxClockInfo(clockType)
		coll.set(field, cret, func() string { return mhz(clock) })
	}

	if reqs.want("mig.mode.current", "mig.mode.pending") {
		migCur, migPend, ret := dev.GetMigMode()
		coll.set("mig.mode.current", ret, func() string { return onOff(migCur == 1) })
		coll.set("mig.mode.pending", ret, func() string { return onOff(migPend == 1) })
	}

	if reqs.want("gsp.mode.current", "gsp.mode.default") {
		gspEnabled, gspDefault, ret := dev.GetGspFirmwareMode()
		coll.set("gsp.mode.current", ret, func() string { return onOff(gspEnabled) })
		coll.set("gsp.mode.default", ret, func() string { return onOff(gspDefault) })
	}

	if reqs.want("c2c.mode") {
		c2c, ret := dev.GetC2cModeInfoV1()
		coll.set("c2c.mode", ret, func() string { return onOff(c2c.IsC2cEnabled != 0) })
	}

	if reqs.want("protected_memory.total", "protected_memory.used", "protected_memory.free") {
		protected, ret := dev.GetConfComputeProtectedMemoryUsage()
		coll.set("protected_memory.total", ret, func() string { return mib(protected.Total) })
		coll.set("protected_memory.used", ret, func() string { return mib(protected.Used) })
		coll.set("protected_memory.free", ret, func() string { return mib(protected.Free) })
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("device collection interrupted: %w", err)
	}

	collectFabric(dev, coll, reqs)
	collectPlatform(dev, coll, reqs)

	if reqs.want("hostname") {
		hostname, ret := dev.GetHostname_v1()
		coll.set("hostname", ret, func() string { return hostname })
	}

	if reqs.want("bbx.time_run") {
		bbx, ret := dev.GetBBXTimeData_v1()
		coll.set("bbx.time_run", ret, func() string { return fmt.Sprintf("%d seconds", bbx.TimeRun) })
	}

	if reqs.want("gpu_uptime") {
		var seconds uint32

		ret := nvml.ERROR_FUNCTION_NOT_FOUND
		if b.avail.Load().has("nvmlDeviceGetGpuUptime_v1") {
			seconds, ret = b.api.deviceGetGpuUptimeV1(dev.raw())
		}

		coll.set("gpu_uptime", ret, func() string { return fmt.Sprintf("%d seconds", seconds) })
	}

	if len(coll.denied) > 0 && !b.permLogged {
		b.permLogged = true

		b.logger.Warn("some NVML readings are permission-denied and will be absent",
			"fields", fmt.Sprintf("%v", coll.denied))
	}

	if coll.fatal != nil {
		return nil, &lifecycleRetError{ret: *coll.fatal}
	}

	return coll.values, nil
}

// formatFieldValueNsToUs converts NVML's nanosecond clocks-event-reason
// counters to fractional microseconds so the exporter's _seconds conversion
// retains full nanosecond precision.
func formatFieldValueNsToUs(v float64) string {
	return strconv.FormatFloat(v/1000.0, 'f', -1, 64) + " us"
}

const powerScopeModule uint32 = 1

func formatFieldValueMwToW(v float64) string {
	return strconv.FormatFloat(v/1000.0, 'f', -1, 64) + " W"
}

// allFieldValueEntries is the read-only catalog of fields served by
// nvmlDeviceGetFieldValues. newPlan filters this table once per QueryFunc into
// an immutable slice; callers must never mutate it in place.
//
//nolint:gochecknoglobals // read-only lookup table
var allFieldValueEntries = []fieldValueEntry{
	{
		field: "power.draw.average", id: nvml.FI_DEV_POWER_AVERAGE,
		format: formatFieldValueMwToW,
	},
	{
		field: "power.draw.instant", id: nvml.FI_DEV_POWER_INSTANT,
		format: formatFieldValueMwToW,
	},
	{
		field: "module.power.draw.average", id: nvml.FI_DEV_POWER_AVERAGE, scopeID: powerScopeModule,
		format: formatFieldValueMwToW,
	},
	{
		field: "module.power.draw.instant", id: nvml.FI_DEV_POWER_INSTANT, scopeID: powerScopeModule,
		format: formatFieldValueMwToW,
	},
	{
		field: "module.power.limit", id: nvml.FI_DEV_POWER_REQUESTED_LIMIT, scopeID: powerScopeModule,
		format: formatFieldValueMwToW,
	},
	{
		field: "module.enforced.power.limit", id: nvml.FI_DEV_POWER_CURRENT_LIMIT, scopeID: powerScopeModule,
		format: formatFieldValueMwToW,
	},
	{
		field: "module.power.default_limit", id: nvml.FI_DEV_POWER_DEFAULT_LIMIT, scopeID: powerScopeModule,
		format: formatFieldValueMwToW,
	},
	{
		field: "module.power.min_limit", id: nvml.FI_DEV_POWER_MIN_LIMIT, scopeID: powerScopeModule,
		format: formatFieldValueMwToW,
	},
	{
		field: "module.power.max_limit", id: nvml.FI_DEV_POWER_MAX_LIMIT, scopeID: powerScopeModule,
		format: formatFieldValueMwToW,
	},
	{
		field: gpuTemperatureField, id: gpuTempFieldID, optional: true,
		format: func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) },
	},
	{
		field: "temperature.memory", id: nvml.FI_DEV_MEMORY_TEMP, bare: true,
		format: func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) },
	},
	{
		field: "clocks_event_reasons_counters.sw_power_cap", id: nvml.FI_DEV_CLOCKS_EVENT_REASON_SW_POWER_CAP,
		format: formatFieldValueNsToUs,
	},
	{
		field: "clocks_event_reasons_counters.sync_boost", id: nvml.FI_DEV_CLOCKS_EVENT_REASON_SYNC_BOOST,
		format: formatFieldValueNsToUs,
	},
	{
		field:  "clocks_event_reasons_counters.sw_thermal_slowdown",
		id:     nvml.FI_DEV_CLOCKS_EVENT_REASON_SW_THERM_SLOWDOWN,
		format: formatFieldValueNsToUs,
	},
	{
		field:  "clocks_event_reasons_counters.hw_thermal_slowdown",
		id:     nvml.FI_DEV_CLOCKS_EVENT_REASON_HW_THERM_SLOWDOWN,
		format: formatFieldValueNsToUs,
	},
	{
		field:  "clocks_event_reasons_counters.hw_power_brake_slowdown",
		id:     nvml.FI_DEV_CLOCKS_EVENT_REASON_HW_POWER_BRAKE_SLOWDOWN,
		format: formatFieldValueNsToUs,
	},
	{
		field: "reset_status.reset_required", id: nvml.FI_DEV_RESET_STATUS,
		format: func(v float64) string { return yesNo(v != 0) },
	},
	{
		field: "reset_status.drain_and_reset_recommended", id: nvml.FI_DEV_DRAIN_AND_RESET_STATUS,
		format: func(v float64) string { return yesNo(v != 0) },
	},
	{
		field: "gpu_recovery_action", id: nvml.FI_DEV_GET_GPU_RECOVERY_ACTION,
		format: func(v float64) string { return recoveryActionStr(uint64(v)) },
	},
	{
		field: "edpp_multiplier", id: edppMultiplierFieldID,
		format: func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) + " %" },
	},
}

// collectFieldValues batches everything served by nvmlDeviceGetFieldValues.
// The field-ID choices are trace-verified against nvidia-smi's own calls.
//
//nolint:cyclop // one linear pass over the batched entries and their outcomes
func (b *Backend) collectFieldValues(dev device, coll *devCollector, reqs plan) {
	wanted := reqs.fieldValueEntries
	if len(wanted) == 0 {
		return
	}

	values := make([]nvml.FieldValue, len(wanted))
	for i, e := range wanted {
		values[i].FieldId = e.id
		values[i].ScopeId = e.scopeID
		// Some drivers (verified on GB10 580.173.02) leave unimplemented slots
		// untouched, so zero-initialized NvmlReturn would look like SUCCESS.
		values[i].NvmlReturn = uint32(nvml.ERROR_NOT_SUPPORTED)
	}

	ret := dev.GetFieldValues(values)
	if ret != nvml.SUCCESS {
		for _, entry := range wanted {
			switch {
			case entry.optional:
				if isLifecycleError(ret) {
					coll.classify(entry.field, ret)
				}
			case entry.bare:
				coll.setBare(entry.field, ret, nil)
			default:
				coll.set(entry.field, ret, nil)
			}
		}

		return
	}

	for i, entry := range wanted {
		fieldValue := values[i]
		//nolint:gosec // G115: the field carries an nvmlReturn_t
		fret := nvml.Return(fieldValue.NvmlReturn)
		value, decodeOK := decodeFieldValue(fieldValue)

		switch {
		case fret != nvml.SUCCESS && entry.optional:
			if isLifecycleError(fret) {
				coll.classify(entry.field, fret)
			}
		case fret != nvml.SUCCESS && entry.bare:
			coll.setBare(entry.field, fret, nil)
		case fret != nvml.SUCCESS:
			coll.set(entry.field, fret, nil)
		case !decodeOK && entry.optional:
			continue
		case !decodeOK:
			// an unknown value type from a newer driver: absent, never a panic
			b.logger.Warn("cannot decode NVML field value",
				"field", entry.field, "value_type", fieldValue.ValueType)
			coll.set(entry.field, nvml.SUCCESS, nil)
		default:
			coll.values[entry.field] = entry.format(value)
		}
	}
}

func decodeFieldValue(fv nvml.FieldValue) (float64, bool) {
	return decodeValue(fv.ValueType, fv.Value[:])
}

// valueSize is the size of the driver's value union (nvmlValue_t).
const valueSize = 8

// decodeValue reads one driver value union by its value type. raw must hold
// the union's valueSize bytes.
//
//nolint:gosec // G115: reinterpreting the C value union's bytes is the point
func decodeValue(valueType uint32, raw []byte) (float64, bool) {
	switch valueType {
	case uint32(nvml.VALUE_TYPE_DOUBLE):
		return math.Float64frombits(binary.LittleEndian.Uint64(raw)), true
	case uint32(nvml.VALUE_TYPE_UNSIGNED_INT):
		return float64(binary.LittleEndian.Uint32(raw)), true
	case uint32(nvml.VALUE_TYPE_UNSIGNED_LONG), uint32(nvml.VALUE_TYPE_UNSIGNED_LONG_LONG):
		return float64(binary.LittleEndian.Uint64(raw)), true
	case uint32(nvml.VALUE_TYPE_SIGNED_LONG_LONG):
		return float64(int64(binary.LittleEndian.Uint64(raw))), true
	case uint32(nvml.VALUE_TYPE_SIGNED_INT):
		return float64(int32(binary.LittleEndian.Uint32(raw))), true
	default:
		return 0, false
	}
}

type eccCounterSpec struct {
	field   nvidiasmi.QField
	errType nvml.MemoryErrorType
	cntType nvml.EccCounterType
	loc     nvml.MemoryLocation
}

type eccTotalSpec struct {
	field   nvidiasmi.QField
	errType nvml.MemoryErrorType
	cntType nvml.EccCounterType
}

// buildRequestedECCSpecs precomputes the requested ECC counter and total specs
// once per QueryFunc so collectEccCounters does no string formatting or map
// lookups during scrapes.
func buildRequestedECCSpecs(requested map[nvidiasmi.QField]bool) ([]eccCounterSpec, []eccTotalSpec) {
	kinds := []struct {
		name    string
		errType nvml.MemoryErrorType
	}{
		{"corrected", nvml.MEMORY_ERROR_TYPE_CORRECTED},
		{"uncorrected", nvml.MEMORY_ERROR_TYPE_UNCORRECTED},
	}
	counters := []struct {
		name    string
		cntType nvml.EccCounterType
	}{
		{"volatile", nvml.VOLATILE_ECC},
		{"aggregate", nvml.AGGREGATE_ECC},
	}
	locations := []struct {
		name string
		loc  nvml.MemoryLocation
	}{
		{"device_memory", nvml.MEMORY_LOCATION_DEVICE_MEMORY},
		{"dram", nvml.MEMORY_LOCATION_DRAM},
		{"register_file", nvml.MEMORY_LOCATION_REGISTER_FILE},
		{"l1_cache", nvml.MEMORY_LOCATION_L1_CACHE},
		{"l2_cache", nvml.MEMORY_LOCATION_L2_CACHE},
		{"texture_memory", nvml.MEMORY_LOCATION_TEXTURE_MEMORY},
		{"cbu", nvml.MEMORY_LOCATION_CBU},
		{"sram", nvml.MEMORY_LOCATION_SRAM},
	}

	var (
		eccCounters []eccCounterSpec
		eccTotals   []eccTotalSpec
	)

	for _, kind := range kinds {
		for _, cnt := range counters {
			prefix := "ecc.errors." + kind.name + "." + cnt.name + "."
			for _, loc := range locations {
				if field := nvidiasmi.QField(prefix + loc.name); requested[field] {
					eccCounters = append(eccCounters, eccCounterSpec{field, kind.errType, cnt.cntType, loc.loc})
				}
			}

			if totalField := nvidiasmi.QField(prefix + "total"); requested[totalField] {
				eccTotals = append(eccTotals, eccTotalSpec{totalField, kind.errType, cnt.cntType})
			}
		}
	}

	return eccCounters, eccTotals
}

func collectEccCounters(dev device, coll *devCollector, reqs plan) {
	for _, spec := range reqs.eccCounters {
		v, ret := dev.GetMemoryErrorCounter(spec.errType, spec.cntType, spec.loc)
		coll.set(spec.field, ret, func() string { return strconv.FormatUint(v, 10) })
	}

	for _, spec := range reqs.eccTotals {
		v, ret := dev.GetTotalEccErrors(spec.errType, spec.cntType)
		coll.set(spec.field, ret, func() string { return strconv.FormatUint(v, 10) })
	}
}

func collectSramEcc(dev device, coll *devCollector, reqs plan) {
	sramFields := []nvidiasmi.QField{
		"ecc.errors.uncorrected.volatile.sram.parity", "ecc.errors.uncorrected.volatile.sram.secded",
		"ecc.errors.uncorrected.aggregate.sram.parity", "ecc.errors.uncorrected.aggregate.sram.secded",
		"ecc.errors.uncorrected.aggregate.sram.thresholdExceeded",
		"ecc.errors.uncorrected.aggregate.sram.l2", "ecc.errors.uncorrected.aggregate.sram.sm",
		"ecc.errors.uncorrected.aggregate.sram.mcu", "ecc.errors.uncorrected.aggregate.sram.pcie",
		"ecc.errors.uncorrected.aggregate.sram.other",
	}
	if !reqs.want(sramFields...) {
		return
	}

	status, ret := dev.GetSramEccErrorStatus()

	set := func(field nvidiasmi.QField, v uint64) {
		coll.set(field, ret, func() string { return strconv.FormatUint(v, 10) })
	}

	set("ecc.errors.uncorrected.volatile.sram.parity", status.VolatileUncParity)
	set("ecc.errors.uncorrected.volatile.sram.secded", status.VolatileUncSecDed)
	set("ecc.errors.uncorrected.aggregate.sram.parity", status.AggregateUncParity)
	set("ecc.errors.uncorrected.aggregate.sram.secded", status.AggregateUncSecDed)
	coll.set("ecc.errors.uncorrected.aggregate.sram.thresholdExceeded", ret,
		func() string { return yesNo(status.BThresholdExceeded != 0) })
	set("ecc.errors.uncorrected.aggregate.sram.l2", status.AggregateUncBucketL2)
	set("ecc.errors.uncorrected.aggregate.sram.sm", status.AggregateUncBucketSm)
	set("ecc.errors.uncorrected.aggregate.sram.mcu", status.AggregateUncBucketMcu)
	set("ecc.errors.uncorrected.aggregate.sram.pcie", status.AggregateUncBucketPcie)
	set("ecc.errors.uncorrected.aggregate.sram.other", status.AggregateUncBucketOther)
}

// collectFabric fills the fabric.* fields. When there is no fabric (state 0
// or the call fails), every field prints the bare N/A token
// (capture-verified). Lifecycle-class failures still poison the cycle.
func collectFabric(dev device, coll *devCollector, reqs plan) {
	fabricFields := []nvidiasmi.QField{
		"fabric.state", "fabric.status", "fabric.cliqueId", "fabric.clusterUuid",
	}
	if !reqs.want(fabricFields...) {
		return
	}

	info, ret := dev.GetGpuFabricInfoV2()
	if ret != nvml.SUCCESS || info.State == 0 {
		coll.classify("fabric.state", ret)

		for _, f := range fabricFields {
			coll.values[f] = tokenBareNotAvailable
		}

		return
	}

	coll.values["fabric.state"] = fabricStateStr(info.State)

	// Per nvml.h, info.Status is valid only when info.State is
	// NVML_GPU_FABRIC_STATE_COMPLETED (3).
	status := tokenBareNotAvailable
	if info.State == 3 {
		status = "Success"

		fabricStatus := nvml.Return(info.Status) //nolint:gosec // G115: the field carries an nvmlReturn_t
		if fabricStatus != nvml.SUCCESS {
			// a completed probe can still carry a lifecycle-class status
			coll.classify("fabric.status", fabricStatus)

			status = strconv.FormatUint(uint64(info.Status), 10)
		}
	}

	coll.values["fabric.status"] = status
	coll.values["fabric.cliqueId"] = strconv.FormatUint(uint64(info.CliqueId), 10)
	coll.values["fabric.clusterUuid"] = uuidBytes(info.ClusterUuid)
}

func collectPlatform(dev device, coll *devCollector, reqs plan) {
	if !reqs.want("platform.chassis_serial_number", "platform.slot_number", "platform.tray_index",
		"platform.host_id", "platform.peer_type", "platform.module_id", "platform.gpu_fabric_guid") {
		return
	}

	info, ret := dev.GetPlatformInfo()

	coll.set("platform.chassis_serial_number", ret, func() string { return cstr(info.ChassisSerialNumber[:]) })
	coll.set("platform.slot_number", ret, func() string { return formatPlatformUint8(info.SlotNumber) })
	coll.set("platform.tray_index", ret, func() string { return formatPlatformUint8(info.TrayIndex) })
	coll.set("platform.host_id", ret, func() string { return strconv.FormatUint(uint64(info.HostId), 10) })
	coll.set("platform.peer_type", ret, func() string { return peerTypeStr(info.PeerType) })
	coll.set("platform.module_id", ret, func() string { return strconv.FormatUint(uint64(info.ModuleId), 10) })
	coll.set("platform.gpu_fabric_guid", ret, func() string {
		return fmt.Sprintf("0x%016x", binary.LittleEndian.Uint64(info.IbGuid[:8]))
	})
}

// formatPlatformUint8 treats 0xFF (NVML_VALUE_NOT_AVAILABLE truncated to uint8)
// as unavailable so platform.slot_number and platform.tray_index match nvidia-smi.
func formatPlatformUint8(v uint8) string {
	if v == math.MaxUint8 {
		return tokenNotAvailable
	}

	return strconv.FormatUint(uint64(v), 10)
}

// deviceUtil caches one device's per-process utilization lookup within a
// single collection cycle so enabling both compute and graphics process
// collection queries the driver at most once per device and gives dual-context
// PIDs identical utilization values.
type deviceUtil struct {
	byPID     map[uint32]*nvidiasmi.ProcessUtilization
	idle      *nvidiasmi.ProcessUtilization
	supported bool
}

type procInfoKey struct {
	pid uint32
	gi  uint32
	ci  uint32
}

func (b *Backend) listComputeProcesses(dev device) ([]nvml.ProcessInfo, nvml.Return) {
	procs, ret := dev.GetComputeRunningProcesses()
	if ret != nvml.SUCCESS {
		return nil, ret
	}

	mpsProcs, mpsRet := dev.GetMPSComputeRunningProcesses()

	//nolint:exhaustive // all other codes are unexpected failures
	switch mpsRet {
	case nvml.SUCCESS:
		return mergeProcessInfos(procs, mpsProcs), nvml.SUCCESS
	case nvml.ERROR_NOT_SUPPORTED, nvml.ERROR_FUNCTION_NOT_FOUND, nvml.ERROR_NO_PERMISSION:
		return procs, nvml.SUCCESS
	default:
		if isLifecycleError(mpsRet) {
			return nil, mpsRet
		}

		b.extrasFailure("mps-processes", "cannot list MPS compute processes", mpsRet)

		return procs, nvml.SUCCESS
	}
}

func mergeProcessInfos(primary, extra []nvml.ProcessInfo) []nvml.ProcessInfo {
	if len(extra) == 0 {
		return primary
	}

	out := make([]nvml.ProcessInfo, 0, len(primary)+len(extra))
	seen := make(map[procInfoKey]int, len(primary)+len(extra))

	for _, proc := range primary {
		key := procInfoKey{pid: proc.Pid, gi: proc.GpuInstanceId, ci: proc.ComputeInstanceId}
		seen[key] = len(out)
		out = append(out, proc)
	}

	for _, proc := range extra {
		key := procInfoKey{pid: proc.Pid, gi: proc.GpuInstanceId, ci: proc.ComputeInstanceId}
		if idx, exists := seen[key]; exists {
			out[idx] = preferProcessInfoMemory(out[idx], proc)
		} else {
			seen[key] = len(out)
			out = append(out, proc)
		}
	}

	return out
}

func preferProcessInfoMemory(existing, candidate nvml.ProcessInfo) nvml.ProcessInfo {
	if candidate.UsedGpuMemory == math.MaxUint64 {
		return existing
	}

	if existing.UsedGpuMemory == math.MaxUint64 || candidate.UsedGpuMemory > existing.UsedGpuMemory {
		existing.UsedGpuMemory = candidate.UsedGpuMemory
	}

	return existing
}

// collectProcesses lists running processes on each device using the given
// getter (compute or graphics). It fails softly per the Reading contract,
// but lifecycle-class returns still mark the backend for re-initialization so
// the next cycle recovers. The caller holds the backend lock.
func (b *Backend) collectProcesses(
	ctx context.Context,
	list func(device) ([]nvml.ProcessInfo, nvml.Return),
	utilCache map[int]deviceUtil,
) ([]nvidiasmi.ComputeApp, error) {
	if !b.initialized {
		return nil, errors.New("NVML is not initialized (lifecycle error earlier in this cycle)")
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("per-process collection interrupted: %w", err)
	}

	count, ret := b.api.deviceCount()
	if ret != nvml.SUCCESS {
		return nil, b.softLifecycle(ret, errors.New("failed to count devices"))
	}

	var apps []nvidiasmi.ComputeApp

	for deviceIdx := range count {
		devApps, err := b.collectDeviceProcesses(ctx, deviceIdx, list, utilCache)
		if err != nil {
			return nil, err
		}

		if !b.initialized {
			return nil, errors.New("NVML was lost during per-process utilization collection")
		}

		apps = append(apps, devApps...)
	}

	return apps, nil
}

func (b *Backend) collectDeviceProcesses(
	ctx context.Context,
	deviceIdx int,
	list func(device) ([]nvml.ProcessInfo, nvml.Return),
	utilCache map[int]deviceUtil,
) ([]nvidiasmi.ComputeApp, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("per-process collection interrupted: %w", err)
	}

	dev, ret := b.device(deviceIdx)
	if ret != nvml.SUCCESS {
		return nil, b.softLifecycle(ret, fmt.Errorf("failed to get device %d", deviceIdx))
	}

	uuid, ret := dev.GetUUID()
	if ret != nvml.SUCCESS {
		return nil, b.softLifecycle(ret, fmt.Errorf("failed to get device %d uuid", deviceIdx))
	}

	procs, ret := list(dev)
	if ret != nvml.SUCCESS {
		return nil, b.softLifecycle(ret, fmt.Errorf("failed to list processes of device %d", deviceIdx))
	}

	if len(procs) == 0 {
		return nil, nil
	}

	nameAvailable := b.avail.Load().has("nvmlSystemGetProcessName")
	apps := make([]nvidiasmi.ComputeApp, len(procs))

	for i, proc := range procs {
		apps[i] = b.toComputeApp(uuid, proc, nameAvailable)
	}

	util, cached := utilCache[deviceIdx]
	if !cached {
		util = b.collectProcessUtilization(dev)
		utilCache[deviceIdx] = util
	}

	applyProcessUtilization(apps, procs, util)

	return apps, nil
}

func applyProcessUtilization(apps []nvidiasmi.ComputeApp, procs []nvml.ProcessInfo, util deviceUtil) {
	if !util.supported {
		return
	}

	for i, proc := range procs {
		if sample, found := util.byPID[proc.Pid]; found {
			apps[i].Utilization = sample
		} else {
			apps[i].Utilization = util.idle
		}
	}
}

// processUtilLookback is the stateless lookback window passed to
// nvmlDeviceGetProcessesUtilizationInfo and nvmlDeviceGetProcessUtilization.
// Three seconds spans several internal driver sampling periods so an active
// process always has a recent sample, while bounding how long a recently-idle
// process takes to decay to 0.
const processUtilLookback = 3 * time.Second

// collectProcessUtilization reads recent per-process utilization samples for
// dev and indexes the newest sample per PID. On R550+ drivers it prefers
// nvmlDeviceGetProcessesUtilizationInfo so JPEG and OFA engine utilization are
// included alongside SM, memory, encoder, and decoder. Older drivers fall back
// to nvmlDeviceGetProcessUtilization with JPEG and OFA left nil.
func (b *Backend) collectProcessUtilization(dev device) deviceUtil {
	lastSeen := uint64(max(0, b.now().Add(-processUtilLookback).UnixMicro()))

	if b.avail.Load().has("nvmlDeviceGetProcessesUtilizationInfo") {
		samples, ret := b.api.deviceGetProcessesUtilizationInfo(dev.raw(), lastSeen)

		//nolint:exhaustive // all other codes are unexpected failures
		switch ret {
		case nvml.SUCCESS, nvml.ERROR_NOT_FOUND:
			return buildProcessUtilization6(samples)
		case nvml.ERROR_FUNCTION_NOT_FOUND:
			// fall back to GetProcessUtilization
		case nvml.ERROR_NOT_SUPPORTED, nvml.ERROR_NO_PERMISSION:
			return deviceUtil{}
		default:
			b.extrasFailure("process-utilization", "cannot read per-process utilization", ret)

			return deviceUtil{}
		}
	}

	samples, ret := dev.GetProcessUtilization(lastSeen)

	//nolint:exhaustive // all other codes are unexpected failures
	switch ret {
	case nvml.SUCCESS, nvml.ERROR_NOT_FOUND:
		return buildProcessUtilization4(samples)
	case nvml.ERROR_NOT_SUPPORTED, nvml.ERROR_FUNCTION_NOT_FOUND, nvml.ERROR_NO_PERMISSION:
		return deviceUtil{}
	default:
		b.extrasFailure("process-utilization", "cannot read per-process utilization", ret)

		return deviceUtil{}
	}
}

func buildProcessUtilization6(samples []nvml.ProcessUtilizationInfo_v1) deviceUtil {
	converted := make([]procUtilSample, len(samples))
	for idx, sample := range samples {
		converted[idx] = procUtilSample{
			timeStamp: sample.TimeStamp,
			pid:       sample.Pid,
			sm:        sample.SmUtil,
			mem:       sample.MemUtil,
			enc:       sample.EncUtil,
			dec:       sample.DecUtil,
			jpg:       sample.JpgUtil,
			ofa:       sample.OfaUtil,
		}
	}

	return indexProcessUtilization(converted, true)
}

func buildProcessUtilization4(samples []nvml.ProcessUtilizationSample) deviceUtil {
	converted := make([]procUtilSample, len(samples))
	for idx, sample := range samples {
		converted[idx] = procUtilSample{
			timeStamp: sample.TimeStamp,
			pid:       sample.Pid,
			sm:        sample.SmUtil,
			mem:       sample.MemUtil,
			enc:       sample.EncUtil,
			dec:       sample.DecUtil,
		}
	}

	return indexProcessUtilization(converted, false)
}

type procUtilSample struct {
	timeStamp                   uint64
	pid                         uint32
	sm, mem, enc, dec, jpg, ofa uint32
}

func indexProcessUtilization(samples []procUtilSample, includeJPEGOFA bool) deviceUtil {
	latest := make(map[uint32]procUtilSample, len(samples))
	for _, sample := range samples {
		if prev, ok := latest[sample.pid]; !ok || sample.timeStamp >= prev.timeStamp {
			latest[sample.pid] = sample
		}
	}

	byPID := make(map[uint32]*nvidiasmi.ProcessUtilization, len(latest))
	for pid, sample := range latest {
		util := &nvidiasmi.ProcessUtilization{
			SMRatio:      nvmlUtilRatio(sample.sm),
			MemoryRatio:  nvmlUtilRatio(sample.mem),
			EncoderRatio: nvmlUtilRatio(sample.enc),
			DecoderRatio: nvmlUtilRatio(sample.dec),
		}
		if includeJPEGOFA {
			util.JPEGRatio = nvmlUtilRatio(sample.jpg)
			util.OFARatio = nvmlUtilRatio(sample.ofa)
		}

		byPID[pid] = util
	}

	zero := 0.0
	idle := &nvidiasmi.ProcessUtilization{
		SMRatio:      &zero,
		MemoryRatio:  &zero,
		EncoderRatio: &zero,
		DecoderRatio: &zero,
	}

	if includeJPEGOFA {
		idle.JPEGRatio = &zero
		idle.OFARatio = &zero
	}

	return deviceUtil{byPID: byPID, idle: idle, supported: true}
}

func nvmlUtilRatio(pct uint32) *float64 {
	if pct > 100 {
		return nil
	}

	val := float64(pct) / 100.0

	return &val
}

// toComputeApp formats an NVML process entry into the exporter's per-process record.
func (b *Backend) toComputeApp(uuid string, proc nvml.ProcessInfo, nameAvailable bool) nvidiasmi.ComputeApp {
	name, nret := "", nvml.ERROR_FUNCTION_NOT_FOUND
	if nameAvailable {
		name, nret = b.api.processName(int(proc.Pid))
	}

	if nret != nvml.SUCCESS {
		name = tok(nret)
	}

	usedMemory := mib(proc.UsedGpuMemory)
	if proc.UsedGpuMemory == math.MaxUint64 {
		// NVML reports "value unknown" as ~0; nvidia-smi prints the
		// absent token in that case (Windows WDDM behavior)
		usedMemory = tokenNotAvailable
	}

	return nvidiasmi.ComputeApp{
		GPUUUID:           nvidiasmi.NormalizeUUID(uuid),
		PID:               strconv.FormatUint(uint64(proc.Pid), 10),
		ProcessName:       name,
		UsedMemory:        usedMemory,
		GPUInstanceID:     migAppID(proc.GpuInstanceId),
		ComputeInstanceID: migAppID(proc.ComputeInstanceId),
	}
}

// softLifecycle marks the backend for re-initialization on lifecycle-class
// returns but keeps the error plain: per-process failures never fail the
// collection or trigger shutdown-on-error, per the Reading contract.
func (b *Backend) softLifecycle(ret nvml.Return, err error) error {
	if isLifecycleError(ret) {
		b.markLost()
	}

	return fmt.Errorf("%w: %s", err, retString(ret))
}

// pcieThroughputKBMultiplier converts the driver's PCIe throughput reading
// to bytes per second. NVML documents the unit as "KB/s", whether that is
// 1000 or 1024 bytes is pending live calibration, 1000 until proven
// otherwise.
const pcieThroughputKBMultiplier = 1000

// nvlinkThroughputKiBMultiplier converts NVML's KiB NVLink throughput counters
// to bytes.
const nvlinkThroughputKiBMultiplier = 1024

// collectExtras gathers the backend-specific readings that live outside the
// query-field schema. Extras fail softly per the Reading contract: a family
// that cannot be read is simply absent and the collection stays green. A
// lifecycle-class return still marks the backend for re-initialization and
// aborts the remaining extras work, since after markLost the library is
// already shut down, and whatever was collected before the abort is kept. The
// caller holds the backend lock.
//
//nolint:cyclop // one linear pass over the extras families with per-device fallbacks
func (b *Backend) collectExtras(ctx context.Context, opts CollectOptions) collect.Extras {
	extras := collect.Extras{CUDAVersion: b.lastCUDAVersion}

	if !b.initialized {
		// a lifecycle error earlier in this cycle already tore NVML down
		return extras
	}

	version, ret := 0, nvml.ERROR_FUNCTION_NOT_FOUND
	if b.avail.Load().has("nvmlSystemGetCudaDriverVersion") {
		version, ret = b.api.cudaDriverVersion()
	}

	switch {
	case ret == nvml.SUCCESS:
		b.lastCUDAVersion = cudaVersionStr(version)
		extras.CUDAVersion = b.lastCUDAVersion
	case isLifecycleError(ret):
		b.markLost()

		return extras
	default:
		b.warnOnce("cuda-version", "cannot read the CUDA version", ret)
	}

	if !opts.hasDeviceExtras() {
		return extras
	}

	count, ret := b.api.deviceCount()
	if ret != nvml.SUCCESS {
		b.extrasFailure("extras", "failed to enumerate devices for the extra metrics", ret)

		return extras
	}

	seenGIs := map[string]bool{}

	for deviceIdx := range count {
		if ctx.Err() != nil {
			return extras
		}

		if !b.collectDeviceExtras(ctx, deviceIdx, opts, &extras, seenGIs) {
			return extras
		}
	}

	if opts.MIG || opts.GPM {
		// only after a complete pass: an aborted cycle must not mistake
		// unvisited GPU instances for disappeared ones
		b.dropOrphanGPMStates(seenGIs)
	}

	return extras
}

// collectDeviceExtras gathers one device's extras families. Reports whether
// extras collection may continue: a non-lifecycle failure skips just this
// device, a lifecycle-class one aborts the pass.
//
//nolint:cyclop // flat per-family dispatch
func (b *Backend) collectDeviceExtras(
	ctx context.Context,
	deviceIdx int,
	opts CollectOptions,
	extras *collect.Extras,
	seenGIs map[string]bool,
) bool {
	dev, ret := b.device(deviceIdx)
	if ret != nvml.SUCCESS {
		return b.extrasFailure("extras", "failed to get a device for the extra metrics", ret)
	}

	uuid, ret := dev.GetUUID()
	if ret != nvml.SUCCESS {
		return b.extrasFailure("extras", "failed to get a device uuid for the extra metrics", ret)
	}

	uuid = nvidiasmi.NormalizeUUID(uuid)

	if opts.Energy && !b.collectEnergy(dev, uuid, extras) {
		return false
	}

	// Field-value extras run before GPM so we know whether C2C links are
	// present before requesting C2C GPM metrics.
	c2cActive, ok := b.collectFieldValueExtras(dev, uuid, opts, extras)
	if !ok {
		return false
	}

	// GPM runs before collectPcie so non-MIG Hopper+ GPUs fill PCIe throughput
	// from the non-blocking GPM sample window instead of sleeping 40ms in
	// GetPcieThroughput.
	if opts.GPM && !b.collectGPM(dev, uuid, extras, seenGIs, c2cActive) {
		return false
	}

	if opts.PCIeThroughput && !b.collectPcie(ctx, dev, uuid, extras) {
		return false
	}

	if opts.Fans && !b.collectFans(dev, uuid, extras) {
		return false
	}

	if opts.BAR1 && !b.collectBAR1(dev, uuid, extras) {
		return false
	}

	if opts.TemperatureThresholds && !b.collectTemperatureThresholds(dev, uuid, extras) {
		return false
	}

	if opts.PowerSource && !b.collectPowerSource(dev, uuid, extras) {
		return false
	}

	return b.collectExtendedDeviceExtras(dev, uuid, opts, extras, seenGIs)
}

//nolint:cyclop // flat per-family dispatch
func (b *Backend) collectExtendedDeviceExtras(
	dev device,
	uuid string,
	opts CollectOptions,
	extras *collect.Extras,
	seenGIs map[string]bool,
) bool {
	if opts.RepairStatus && !b.collectRepairStatus(dev, uuid, extras) {
		return false
	}

	if opts.VirtualizationMode && !b.collectVirtualizationMode(dev, uuid, extras) {
		return false
	}

	if opts.PowerMizerMode && !b.collectPowerMizerMode(dev, uuid, extras) {
		return false
	}

	if opts.PCIeRuntimePM && !b.collectPCIeRuntimePM(dev, uuid, extras) {
		return false
	}

	if opts.MIG && !b.collectMIG(dev, uuid, extras, seenGIs) {
		return false
	}

	// after the virtualization mode gauge, whose reading it reuses
	if opts.VGPU && !b.collectVGPU(dev, uuid, extras) {
		return false
	}

	return true
}

func (b *Backend) queryExtraFieldValues(
	dev device,
	family, errMsg string,
	values []nvml.FieldValue,
) (bool, bool) {
	// Pre-fill each slot with ERROR_NOT_SUPPORTED: some drivers (verified on
	// GB10 580.173.02) leave unimplemented slots untouched, so zero-initialized
	// NvmlReturn would otherwise decode as SUCCESS + 0.0.
	for i := range values {
		values[i].NvmlReturn = uint32(nvml.ERROR_NOT_SUPPORTED)
	}

	ret := dev.GetFieldValues(values)

	//nolint:exhaustive // all other codes are unexpected failures
	switch ret {
	case nvml.SUCCESS:
		return true, true
	case nvml.ERROR_NOT_SUPPORTED, nvml.ERROR_FUNCTION_NOT_FOUND:
		return true, false
	default:
		return b.extrasFailure(family, errMsg, ret), false
	}
}

func scaleCounterKiB(val *uint64) *uint64 {
	if val == nil {
		return nil
	}

	return new(*val * nvlinkThroughputKiBMultiplier)
}

// decodeExtraFieldCounter decodes one uint64 counter from a FieldValue entry.
// Unsupported or absent returns yield (nil, true). Lifecycle-class returns
// mark the backend lost and return (nil, false).
func (b *Backend) decodeExtraFieldCounter(family string, fieldValue nvml.FieldValue) (*uint64, bool) {
	fret := nvml.Return(fieldValue.NvmlReturn) //nolint:gosec // G115: the field carries an nvmlReturn_t

	//nolint:exhaustive // all other codes are unexpected failures
	switch fret {
	case nvml.SUCCESS:
		val, ok := decodeFieldValue(fieldValue)
		if !ok || val < 0 || math.IsNaN(val) || math.IsInf(val, 0) {
			return nil, true
		}

		count := uint64(val)

		return &count, true
	case nvml.ERROR_NOT_SUPPORTED, nvml.ERROR_FUNCTION_NOT_FOUND, nvml.ERROR_NOT_FOUND,
		nvml.ERROR_NO_DATA, nvml.ERROR_INVALID_ARGUMENT:
		return nil, true
	default:
		return nil, b.extrasFailure(family, "cannot read an NVML field counter", fret)
	}
}

// collectEnergy appends one device's cumulative energy reading. A device
// that cannot report it (pre-Volta) is skipped silently; other persistent
// failures are logged once. Reports whether extras collection may continue.
func (b *Backend) collectEnergy(dev device, uuid string, extras *collect.Extras) bool {
	millijoules, ret := dev.GetTotalEnergyConsumption()

	//nolint:exhaustive // every other return is a plain failure
	switch ret {
	case nvml.SUCCESS:
		extras.Energy = append(extras.Energy, collect.EnergyCounter{
			UUID:   uuid,
			Joules: float64(millijoules) / 1000.0,
		})
	case nvml.ERROR_NOT_SUPPORTED:
	default:
		return b.extrasFailure("energy", "cannot read the GPU energy counter", ret)
	}

	return true
}

// collectPcie appends one device's PCIe throughput sample. The two
// directions are sampled over two consecutive 20ms driver windows, not one
// simultaneous pair. Reports whether extras collection may continue.
func (b *Backend) collectPcie(
	ctx context.Context,
	dev device,
	uuid string,
	extras *collect.Extras,
) bool {
	for _, sample := range extras.PCIe {
		if sample.UUID == uuid {
			return true
		}
	}

	tx, ret := dev.GetPcieThroughput(nvml.PCIE_UTIL_TX_BYTES)
	if ret != nvml.SUCCESS {
		return b.extrasFailure("pcie", "cannot sample the PCIe throughput", ret)
	}

	if ctx.Err() != nil {
		return false
	}

	rx, ret := dev.GetPcieThroughput(nvml.PCIE_UTIL_RX_BYTES)
	if ret != nvml.SUCCESS {
		return b.extrasFailure("pcie", "cannot sample the PCIe throughput", ret)
	}

	extras.PCIe = append(extras.PCIe, collect.PCIeThroughput{
		UUID:             uuid,
		TXBytesPerSecond: float64(tx) * pcieThroughputKBMultiplier,
		RXBytesPerSecond: float64(rx) * pcieThroughputKBMultiplier,
	})

	return true
}

// extrasFailure folds a failed extras call: a lifecycle-class return marks
// the backend for re-initialization and stops the remaining extras work,
// anything else skips just this reading. Either way the failure is logged
// once per family. Reports whether extras collection may continue.
func (b *Backend) extrasFailure(family, msg string, ret nvml.Return) bool {
	b.warnOnce(family, msg, ret)

	if isLifecycleError(ret) {
		b.markLost()

		return false
	}

	return true
}

// warnOnce logs a warning the first time a family fails, so a persistent
// extras failure stays visible without flooding the log on every cycle.
func (b *Backend) warnOnce(family, msg string, ret nvml.Return) {
	if b.extrasWarned[family] {
		return
	}

	if b.extrasWarned == nil {
		b.extrasWarned = map[string]bool{}
	}

	b.extrasWarned[family] = true

	b.logger.Warn(msg, "family", family, "nvml_return", retString(ret))
}

// refreshAvailability re-probes the guarded exports. It runs after every
// successful initialization, not once per process: the backend re-opens NVML
// during lifecycle recovery, which is exactly when the driver may have been
// upgraded underneath it and the export set may differ.
func (b *Backend) refreshAvailability() {
	avail := probeSymbols(b.api.lookupSymbol, guardedSymbols)
	b.avail.Store(avail)
	avail.log(b.logger)
}

// device wraps a driver device handle so that every entry point it exposes is
// guarded by the current availability snapshot.
//
// code must never receive a raw handle.
//
//nolint:ireturn // handing back the guarded interface is the point: collector
func (b *Backend) device(index int) (device, nvml.Return) {
	dev, ret := b.api.deviceByIndex(index)
	if ret != nvml.SUCCESS {
		return nil, ret
	}

	return guardedDevice{dev: dev, avail: b.avail.Load()}, ret
}
