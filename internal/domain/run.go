package domain

import "time"

// RunStatus is the persisted state of a scheduled run.
type RunStatus string

const (
	StatusRunning     RunStatus = "running"
	StatusSucceeded   RunStatus = "succeeded"
	StatusFailed      RunStatus = "failed"
	StatusInterrupted RunStatus = "interrupted"
)

// RunKey derives the deterministic identity of a scheduled run. Every replica
// computes the same key for the same (pipeline, slot), which is what makes the
// run record a cluster-wide idempotency key.
func RunKey(pipelineID string, slot time.Time) string {
	return pipelineID + "@" + slot.UTC().Format(time.RFC3339)
}

// LeaseName is the distributed lease guarding a pipeline. One lease per
// pipeline means at most one replica executes a pipeline at any moment.
func LeaseName(pipelineID string) string { return "pipeline:" + pipelineID }

// Run is the persisted record of one scheduled slot execution.
type Run struct {
	Key          string
	PipelineID   string
	ScheduledAt  time.Time
	Status       RunStatus
	Owner        string
	FencingToken int64
	Attempt      int
	LastError    string
	RecordsIn    int64
	RecordsOut   int64
}

// Terminal reports whether no replica should ever execute this run again.
func (r Run) Terminal(maxAttempts int) bool {
	return r.Status == StatusSucceeded || (r.Status == StatusFailed && r.Attempt >= maxAttempts)
}

// ClaimRequest asks the run store to atomically take ownership of a run.
type ClaimRequest struct {
	RunKey       string
	PipelineID   string
	ScheduledAt  time.Time
	Owner        string
	FencingToken int64
	MaxAttempts  int
}

// RunOutcome finalizes a run.
type RunOutcome struct {
	Status     RunStatus
	Error      string
	RetryAfter time.Duration // earliest re-claim delay for failed runs
	RecordsIn  int64
	RecordsOut int64
}

// Lease is a held distributed lease. Token is the fencing token: strictly
// increasing per lease name on every change of ownership.
type Lease struct {
	Name      string
	Holder    string
	Token     int64
	ExpiresAt time.Time // store clock; informational
}

// Checkpoint is the last durably loaded source position of a pipeline.
type Checkpoint struct {
	PipelineID   string
	RunKey       string
	Cursor       Cursor
	FencingToken int64
	UpdatedAt    time.Time
}

// RunRequest is an operator's request to run a pipeline now, outside its
// schedule. It executes through the same lease + claim protocol as a
// scheduled slot, with slot = RequestedAt truncated to the second.
type RunRequest struct {
	ID          string
	PipelineID  string
	RequestedBy string
	RequestedAt time.Time
}

// Run request lifecycle states.
const (
	RunRequestPending = "pending"
	RunRequestClaimed = "claimed"
	RunRequestDone    = "done"
	RunRequestExpired = "expired"
)
