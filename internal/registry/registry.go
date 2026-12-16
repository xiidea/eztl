// Package registry maps adapter type names to factories so new sources,
// transforms and destinations plug in without touching the engine.
package registry

import (
	"fmt"
	"sort"
	"sync"

	"github.com/xiidea/eztl/internal/ports"
)

// Factory builds an adapter from its raw (already env-interpolated) config.
type Factory[T any] func(bc ports.BuildContext, raw map[string]any) (T, error)

// Registry is a concurrency-safe name -> factory map for one adapter kind.
type Registry[T any] struct {
	kind      string
	mu        sync.RWMutex
	factories map[string]Factory[T]
}

// New creates an empty registry; kind is used in error messages.
func New[T any](kind string) *Registry[T] {
	return &Registry[T]{kind: kind, factories: map[string]Factory[T]{}}
}

// Register adds a factory. Duplicate names are rejected.
func (r *Registry[T]) Register(name string, f Factory[T]) error {
	if name == "" || f == nil {
		return fmt.Errorf("%s registry: name and factory are required", r.kind)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.factories[name]; dup {
		return fmt.Errorf("%s registry: %q already registered", r.kind, name)
	}
	r.factories[name] = f
	return nil
}

// MustRegister panics on registration errors (for static wiring).
func (r *Registry[T]) MustRegister(name string, f Factory[T]) {
	if err := r.Register(name, f); err != nil {
		panic(err)
	}
}

// Has reports whether name is registered.
func (r *Registry[T]) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.factories[name]
	return ok
}

// Build instantiates the adapter registered under name.
func (r *Registry[T]) Build(name string, bc ports.BuildContext, raw map[string]any) (T, error) {
	r.mu.RLock()
	f, ok := r.factories[name]
	r.mu.RUnlock()
	if !ok {
		var zero T
		return zero, fmt.Errorf("unknown %s type %q (registered: %v)", r.kind, name, r.Names())
	}
	v, err := f(bc, raw)
	if err != nil {
		var zero T
		return zero, fmt.Errorf("%s %q: %w", r.kind, name, err)
	}
	return v, nil
}

// Names lists registered type names, sorted.
func (r *Registry[T]) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.factories))
	for n := range r.factories {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Set groups the three adapter registries.
type Set struct {
	Sources      *Registry[ports.Source]
	Transforms   *Registry[ports.Transformer]
	Destinations *Registry[ports.Destination]
}

// NewSet returns an empty registry set.
func NewSet() *Set {
	return &Set{
		Sources:      New[ports.Source]("source"),
		Transforms:   New[ports.Transformer]("transform"),
		Destinations: New[ports.Destination]("destination"),
	}
}
