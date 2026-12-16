// Package transform provides composable, declaratively configured transforms:
// select, rename, filter, cast (with defaults) and mask.
package transform

import (
	"context"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/ports"
	"github.com/xiidea/eztl/internal/registry"
)

// Chain applies transformers in order; an empty chain is the identity.
type Chain []ports.Transformer

// Transform implements ports.Transformer.
func (c Chain) Transform(ctx context.Context, in []domain.Record) ([]domain.Record, error) {
	var err error
	for _, t := range c {
		if len(in) == 0 {
			return in, nil
		}
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if in, err = t.Transform(ctx, in); err != nil {
			return nil, err
		}
	}
	return in, nil
}

// Func adapts a per-record function. keep=false drops the record.
type Func func(r domain.Record) (keep bool, err error)

// Transform implements ports.Transformer, filtering in place.
func (f Func) Transform(_ context.Context, in []domain.Record) ([]domain.Record, error) {
	out := in[:0]
	for _, r := range in {
		keep, err := f(r)
		if err != nil {
			return nil, err
		}
		if keep {
			out = append(out, r)
		}
	}
	clear(in[len(out):]) // let dropped records be collected
	return out, nil
}

// RegisterBuiltins registers all built-in transforms.
func RegisterBuiltins(r *registry.Registry[ports.Transformer]) {
	r.MustRegister("select", NewSelect)
	r.MustRegister("rename", NewRename)
	r.MustRegister("filter", NewFilter)
	r.MustRegister("cast", NewCast)
	r.MustRegister("mask", NewMask)
}
