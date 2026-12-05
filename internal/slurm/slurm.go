// Package slurm reads per-job GPU allocation files written by Slurm Prolog and
// Epilog hooks and matches them against the detected GPUs and MIG devices.
package slurm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/collect"
	"github.com/utkuozdemir/nvidia_gpu_exporter/internal/nvidiasmi"
)

const (
	jobFileSuffix      = ".job"
	maxJobFiles        = 4096
	maxJobFileBytes    = 4096
	maxGPUTokensPerJob = 128
	maxJobIDLen        = 20
	maxLabelValueLen   = 256
)

// JobRecord is the parsed contents of one <job_id>.job file before device
// resolution against the live GPU table.
type JobRecord struct {
	JobID        string
	JobUser      string
	JobPartition string
	GPUs         []string
}

// ParseJobFile parses a line-oriented key=value job file. The filename must be
// <digits>.job, and any job_id key inside the file must match the filename stem.
func ParseJobFile(filename string, src io.Reader) (JobRecord, error) {
	jobID, err := parseJobFilename(filename)
	if err != nil {
		return JobRecord{}, err
	}

	raw, err := io.ReadAll(io.LimitReader(src, maxJobFileBytes+1))
	if err != nil {
		return JobRecord{}, fmt.Errorf("read job file: %w", err)
	}

	if len(raw) > maxJobFileBytes {
		return JobRecord{}, fmt.Errorf("job file exceeds %d bytes", maxJobFileBytes)
	}

	rec := JobRecord{JobID: jobID}

	for line := range strings.SplitSeq(string(raw), "\n") {
		if err := parseJobLine(&rec, line); err != nil {
			return JobRecord{}, err
		}
	}

	return rec, nil
}

func parseJobFilename(filename string) (string, error) {
	if !strings.HasSuffix(filename, jobFileSuffix) {
		return "", fmt.Errorf("job filename %q must end with %s", filename, jobFileSuffix)
	}

	stem := strings.TrimSuffix(filename, jobFileSuffix)
	if len(stem) == 0 || len(stem) > maxJobIDLen || !isDigits(stem) {
		return "", fmt.Errorf("job filename %q must have a numeric job id (1-%d digits)", filename, maxJobIDLen)
	}

	return stem, nil
}

func parseJobLine(rec *JobRecord, rawLine string) error {
	line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
	if line == "" || strings.HasPrefix(line, "#") {
		return nil
	}

	key, val, ok := strings.Cut(line, "=")
	if !ok {
		return fmt.Errorf("malformed line without '=': %q", line)
	}

	return applyJobField(rec, strings.TrimSpace(key), strings.TrimSpace(val))
}

func applyJobField(rec *JobRecord, key, val string) error {
	switch key {
	case "job_id":
		if val != "" && val != rec.JobID {
			return fmt.Errorf("job_id %q does not match filename id %q", val, rec.JobID)
		}
	case "job_user":
		return setLabelField(&rec.JobUser, "job_user", val)
	case "job_partition":
		return setLabelField(&rec.JobPartition, "job_partition", val)
	case "gpus":
		tokens, err := parseGPUTokens(val)
		if err != nil {
			return err
		}

		rec.GPUs = tokens
	default:
		// Ignore unknown keys so scripts can add fields without breaking older exporters.
	}

	return nil
}

func setLabelField(dst *string, field, val string) error {
	if err := validateLabelValue(field, val); err != nil {
		return err
	}

	*dst = val

	return nil
}

func parseGPUTokens(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}

	var tokens []string

	for part := range strings.SplitSeq(raw, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" || strings.EqualFold(tok, "NoDevFiles") {
			continue
		}

		if err := validateLabelValue("gpu token", tok); err != nil {
			return nil, err
		}

		if len(tokens) >= maxGPUTokensPerJob {
			return nil, fmt.Errorf("job lists more than %d GPU tokens", maxGPUTokensPerJob)
		}

		tokens = append(tokens, tok)
	}

	return tokens, nil
}

func validateLabelValue(field, val string) error {
	if len(val) > maxLabelValueLen {
		return fmt.Errorf("%s exceeds %d bytes", field, maxLabelValueLen)
	}

	if !utf8.ValidString(val) {
		return fmt.Errorf("%s is not valid UTF-8", field)
	}

	for _, ch := range val {
		if ch < 0x20 || ch == 0x7f {
			return fmt.Errorf("%s contains a control character", field)
		}
	}

	return nil
}

func isDigits(val string) bool {
	if val == "" {
		return false
	}

	for idx := range len(val) {
		if val[idx] < '0' || val[idx] > '9' {
			return false
		}
	}

	return true
}

// Reader scans a directory of per-job Slurm allocation files and matches their
// GPU and MIG UUIDs against the detected GPUs and MIG devices. It is safe for
// concurrent use.
type Reader struct {
	dir    string
	logger *slog.Logger

	mu     sync.Mutex
	warned map[string]struct{}
}

// NewReader creates a Slurm job directory reader rooted at dir.
func NewReader(dir string, logger *slog.Logger) *Reader {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return &Reader{
		dir:    dir,
		logger: logger,
		warned: map[string]struct{}{},
	}
}

// Read scans the configured directory and returns all active job allocations
// whose GPU or MIG UUID matches an entry present in table or migs. Errors fail
// softly and are logged once per persistent condition.
func (r *Reader) Read(
	ctx context.Context,
	table *nvidiasmi.Table,
	migs []collect.MIGInstance,
) []collect.SlurmJob {
	if ctx.Err() != nil || table == nil {
		return nil
	}

	cycleWarned := make(map[string]struct{})
	defer r.replaceWarned(cycleWarned)

	root, err := os.OpenRoot(r.dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			r.warnOnce(cycleWarned, "dir:open", "failed to open slurm jobs directory", "dir", r.dir, "err", err)
		}

		return nil
	}

	defer func() { _ = root.Close() }()

	entries, err := readSortedEntries(root)
	if err != nil {
		r.warnOnce(cycleWarned, "dir:read", "failed to read slurm jobs directory", "dir", r.dir, "err", err)

		return nil
	}

	inv := buildInventory(table, migs)

	return r.collectJobs(ctx, root, entries, inv, cycleWarned)
}

func readSortedEntries(root *os.Root) ([]fs.DirEntry, error) {
	dirFile, err := root.Open(".")
	if err != nil {
		return nil, fmt.Errorf("open root directory: %w", err)
	}

	defer func() { _ = dirFile.Close() }()

	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("list directory entries: %w", err)
	}

	slices.SortFunc(entries, func(left, right fs.DirEntry) int {
		return cmp.Compare(left.Name(), right.Name())
	})

	return entries, nil
}

func (r *Reader) collectJobs(
	ctx context.Context,
	root *os.Root,
	entries []fs.DirEntry,
	inv gpuInventory,
	cycleWarned map[string]struct{},
) []collect.SlurmJob {
	seen := make(map[collect.SlurmJob]struct{})

	var jobs []collect.SlurmJob

	scanned := 0

	for _, entry := range entries {
		if ctx.Err() != nil {
			return nil
		}

		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, jobFileSuffix) {
			continue
		}

		if scanned >= maxJobFiles {
			r.warnOnce(cycleWarned, "dir:cap", "slurm jobs directory exceeds file limit, truncating scan",
				"dir", r.dir, "limit", maxJobFiles)

			break
		}

		scanned++

		rec, ok, err := readRegularJobFile(root, entry)
		if err != nil {
			r.warnOnce(cycleWarned, "file:"+name, "skipping invalid slurm job file",
				"dir", r.dir, "file", name, "err", err)

			continue
		}

		if !ok {
			continue
		}

		jobs = r.appendResolved(jobs, seen, cycleWarned, rec, inv)
	}

	sortSlurmJobs(jobs)

	return jobs
}

func readRegularJobFile(root *os.Root, entry fs.DirEntry) (JobRecord, bool, error) {
	if !entry.Type().IsRegular() {
		return JobRecord{}, false, nil
	}

	name := entry.Name()

	file, err := root.Open(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Epilog removed the file between ReadDir and Open.
			return JobRecord{}, false, nil
		}

		return JobRecord{}, false, fmt.Errorf("open %s: %w", name, err)
	}

	defer func() { _ = file.Close() }()

	stat, err := file.Stat()
	if err != nil {
		return JobRecord{}, false, fmt.Errorf("stat %s: %w", name, err)
	}

	if !stat.Mode().IsRegular() {
		return JobRecord{}, false, nil
	}

	rec, err := ParseJobFile(name, file)
	if err != nil {
		return JobRecord{}, false, err
	}

	return rec, true, nil
}

func (r *Reader) appendResolved(
	jobs []collect.SlurmJob,
	seen map[collect.SlurmJob]struct{},
	cycleWarned map[string]struct{},
	rec JobRecord,
	inv gpuInventory,
) []collect.SlurmJob {
	for _, tok := range rec.GPUs {
		uuid, gi, ci, matched := inv.resolve(tok)
		if !matched {
			r.warnOnce(cycleWarned, "tok:"+rec.JobID+":"+tok,
				"slurm job references unknown GPU or MIG UUID",
				"dir", r.dir, "job_id", rec.JobID, "token", tok)

			continue
		}

		job := collect.SlurmJob{
			UUID:              uuid,
			GPUInstanceID:     gi,
			ComputeInstanceID: ci,
			JobID:             rec.JobID,
			JobUser:           rec.JobUser,
			JobPartition:      rec.JobPartition,
		}

		if _, dup := seen[job]; dup {
			continue
		}

		seen[job] = struct{}{}
		jobs = append(jobs, job)
	}

	return jobs
}

func sortSlurmJobs(jobs []collect.SlurmJob) {
	slices.SortFunc(jobs, func(left, right collect.SlurmJob) int {
		return cmp.Or(
			cmp.Compare(left.JobID, right.JobID),
			cmp.Compare(left.UUID, right.UUID),
			cmp.Compare(left.GPUInstanceID, right.GPUInstanceID),
			cmp.Compare(left.ComputeInstanceID, right.ComputeInstanceID),
			cmp.Compare(left.JobUser, right.JobUser),
			cmp.Compare(left.JobPartition, right.JobPartition),
		)
	})
}

type gpuInventory struct {
	byUUID    map[string]bool
	migByUUID map[string]collect.MIGInstance
}

func buildInventory(table *nvidiasmi.Table, migs []collect.MIGInstance) gpuInventory {
	inv := gpuInventory{
		byUUID:    make(map[string]bool, len(table.Rows)),
		migByUUID: make(map[string]collect.MIGInstance, len(migs)),
	}

	for _, row := range table.Rows {
		rawUUID := row.QFieldToCells[nvidiasmi.UUIDQField].RawValue
		if nvidiasmi.IsKnownAbsentValue(rawUUID) {
			continue
		}

		if uuid := nvidiasmi.NormalizeUUID(rawUUID); uuid != "" {
			inv.byUUID[uuid] = true
		}
	}

	for _, mig := range migs {
		if mig.UUID != "" {
			inv.migByUUID[strings.ToLower(mig.UUID)] = mig
		}
	}

	return inv
}

func (inv gpuInventory) resolve(tok string) (string, string, string, bool) {
	if len(tok) >= 4 && strings.EqualFold(tok[:4], "mig-") {
		if mig, ok := inv.migByUUID[strings.ToLower(tok[4:])]; ok {
			return mig.ParentUUID, mig.GPUInstanceID, mig.ComputeInstanceID, true
		}

		return "", "", "", false
	}

	normUUID := nvidiasmi.NormalizeUUID(tok)
	if inv.byUUID[normUUID] {
		return normUUID, "", "", true
	}

	return "", "", "", false
}

func (r *Reader) warnOnce(cycleWarned map[string]struct{}, key, msg string, args ...any) {
	cycleWarned[key] = struct{}{}

	r.mu.Lock()
	_, already := r.warned[key]
	r.mu.Unlock()

	if !already {
		r.logger.Warn(msg, args...)
	}
}

func (r *Reader) replaceWarned(cycleWarned map[string]struct{}) {
	r.mu.Lock()
	r.warned = cycleWarned
	r.mu.Unlock()
}
