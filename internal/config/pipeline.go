package config

import (
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/xiidea/eztl/internal/schedule"
)

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ValidID checks a pipeline id (also used as an API path segment).
func ValidID(id string) bool { return idRe.MatchString(id) }

// ApplyDefaults fills unset pipeline fields with production-safe defaults.
func (p *PipelineConfig) ApplyDefaults() {
	setInt(&p.MaxAttempts, 3)
	setDur(&p.RunTimeout, time.Hour)
	setDur(&p.RunRetryDelay, 30*time.Second)
	if p.MisfireGrace == 0 {
		p.MisfireGrace = 15 * time.Minute
		if p.Schedule.Interval > 0 {
			p.MisfireGrace = p.Schedule.Interval
		}
	}
	setInt(&p.Batch.Size, 500)
	setInt(&p.Batch.Buffer, 4)
	setInt(&p.Batch.TransformWorkers, 1)
	setInt(&p.Batch.LoadWorkers, 1)
	p.Retry = p.Retry.WithDefaults()
}

// Problem is one validation failure; Field is a dotted path ("" = whole pipeline).
type Problem struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func (pr Problem) fieldPath() string {
	if pr.Field == "" {
		return ""
	}
	return "." + pr.Field
}

// Problems validates a (defaulted) pipeline without touching adapters.
func (p PipelineConfig) Problems() []Problem {
	var out []Problem
	add := func(field, format string, args ...any) {
		out = append(out, Problem{Field: field, Message: fmt.Sprintf(format, args...)})
	}
	if !idRe.MatchString(p.ID) {
		add("id", "must match %s, got %q", idRe, p.ID)
	}
	if _, err := schedule.Parse(p.Schedule.Cron, p.Schedule.Interval, p.Schedule.Timezone); err != nil {
		add("schedule", "%v", err)
	}
	if p.MisfireGrace < 0 || p.RunTimeout <= 0 || p.RunRetryDelay < 0 {
		add("", "misfire_grace/run_retry_delay must be >= 0 and run_timeout > 0")
	}
	if p.MaxAttempts < 1 || p.MaxAttempts > 100 {
		add("max_attempts", "must be in [1,100], got %d", p.MaxAttempts)
	}
	b := p.Batch
	if b.Size < 1 || b.Size > 100_000 {
		add("batch.size", "must be in [1,100000], got %d", b.Size)
	}
	if b.Buffer < 1 || b.Buffer > 1024 {
		add("batch.buffer", "must be in [1,1024], got %d", b.Buffer)
	}
	if b.TransformWorkers < 1 || b.TransformWorkers > 64 || b.LoadWorkers < 1 || b.LoadWorkers > 64 {
		add("batch", "transform_workers and load_workers must be in [1,64]")
	}
	if err := p.Retry.Validate(); err != nil {
		add("retry", "%v", err)
	}
	if p.Source.Type == "" {
		add("source.type", "is required")
	}
	if p.Destination.Type == "" {
		add("destination.type", "is required")
	}
	for j, t := range p.Transforms {
		if t.Type == "" {
			add(fmt.Sprintf("transforms[%d].type", j), "is required")
		}
	}
	return out
}

// Validate returns Problems as a single error (nil when valid).
func (p PipelineConfig) Validate() error {
	var errs []error
	for _, pr := range p.Problems() {
		if pr.Field == "" {
			errs = append(errs, errors.New(pr.Message))
		} else {
			errs = append(errs, fmt.Errorf("%s: %s", pr.Field, pr.Message))
		}
	}
	return errors.Join(errs...)
}
