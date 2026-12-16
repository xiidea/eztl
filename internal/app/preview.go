package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/registry"
)

// PreviewResult is a sample of what a pipeline would load.
type PreviewResult struct {
	Extracted int              `json:"extracted"` // records read from the source (first batch)
	Output    int              `json:"output"`    // records after transforms
	Records   []map[string]any `json:"records"`   // up to limit output records
	Truncated bool             `json:"truncated"`
	Duration  int64            `json:"durationMs"`
}

// Preview reads the first batch from the pipeline's source (from the start,
// ignoring any checkpoint) and runs it through the transforms. Nothing is
// written: no destination write, no checkpoint, no run record.
func Preview(ctx context.Context, reg *registry.Set, conns map[string]config.ConnectionConfig, pc config.PipelineConfig, limit int, log *slog.Logger) (PreviewResult, error) {
	start := time.Now()
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	pc.Batch.Size = max(1, min(pc.Batch.Size, limit))
	if pc.Source.Options != nil {
		opts := make(map[string]any, len(pc.Source.Options))
		for k, v := range pc.Source.Options {
			opts[k] = v
		}
		delete(opts, "batch_size") // source-level override would defeat the sample size
		if pg, ok := opts["pagination"].(map[string]any); ok {
			pg2 := make(map[string]any, len(pg))
			for k, v := range pg {
				pg2[k] = v
			}
			pg2["page_size"] = pc.Batch.Size
			opts["pagination"] = pg2
		}
		pc.Source.Options = opts
	}
	m := newConnManager()
	defer m.CloseAll()
	if err := m.Sync(conns); err != nil {
		return PreviewResult{}, err
	}
	p, err := BuildPipeline(pc, reg, m.recorder(), &http.Client{}, log)
	if err != nil {
		return PreviewResult{}, err
	}
	stream, err := p.Source.Open(ctx, "")
	if err != nil {
		return PreviewResult{}, fmt.Errorf("open source: %w", err)
	}
	defer stream.Close()
	batch, err := stream.Next(ctx)
	if errors.Is(err, io.EOF) {
		return PreviewResult{Records: []map[string]any{}, Duration: time.Since(start).Milliseconds()}, nil
	}
	if err != nil {
		return PreviewResult{}, fmt.Errorf("read source: %w", err)
	}
	res := PreviewResult{Extracted: len(batch.Records)}
	out := batch.Records
	if p.Transformer != nil {
		if out, err = p.Transformer.Transform(ctx, out); err != nil {
			return PreviewResult{}, fmt.Errorf("transform: %w", err)
		}
	}
	res.Output = len(out)
	if len(out) > limit {
		out, res.Truncated = out[:limit], true
	}
	res.Records = make([]map[string]any, len(out))
	for i, r := range out {
		res.Records[i] = jsonSafe(r)
	}
	res.Duration = time.Since(start).Milliseconds()
	return res, nil
}

// jsonSafe converts values JSON can't carry faithfully.
func jsonSafe(r domain.Record) map[string]any {
	out := make(map[string]any, len(r))
	for k, v := range r {
		switch x := v.(type) {
		case []byte:
			out[k] = string(x)
		case float64:
			if math.IsNaN(x) || math.IsInf(x, 0) {
				out[k] = fmt.Sprint(x)
			} else {
				out[k] = x
			}
		default:
			out[k] = v
		}
	}
	return out
}
