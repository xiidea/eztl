// Package domain holds the core, infrastructure-free types of the ETL engine.
package domain

// Record is a single row flowing through a pipeline, keyed by field name.
type Record map[string]any

// Clone returns a shallow copy of the record.
func (r Record) Clone() Record {
	out := make(Record, len(r))
	for k, v := range r {
		out[k] = v
	}
	return out
}

// Cursor is an opaque, source-defined position. By convention it is JSON text.
// The empty cursor means "start from the beginning".
type Cursor string

// Batch is a unit of extraction. Cursor is the source position *after* this
// batch; persisting it means every record in the batch has been loaded.
type Batch struct {
	Records []Record
	Cursor  Cursor
}

// CursorScope tells the engine how long a source position stays valid.
type CursorScope int

const (
	// ScopePipeline cursors persist across runs (incremental extraction).
	ScopePipeline CursorScope = iota
	// ScopeRun cursors are only reused to resume the same run (same run_key).
	ScopeRun
)

func (s CursorScope) String() string {
	if s == ScopeRun {
		return "run"
	}
	return "pipeline"
}

// WriteBatch is what destinations receive. RunKey, Seq and FencingToken let a
// destination build idempotency keys or perform its own fencing.
type WriteBatch struct {
	PipelineID   string
	RunKey       string
	Seq          int64
	FencingToken int64
	Records      []Record
}
