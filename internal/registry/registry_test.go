package registry_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/ports"
	"github.com/xiidea/eztl/internal/registry"
)

type upper struct{ field string }

func (u upper) Transform(_ context.Context, in []domain.Record) ([]domain.Record, error) {
	for _, r := range in {
		if s, ok := r[u.field].(string); ok {
			r[u.field] = strings.ToUpper(s)
		}
	}
	return in, nil
}

func newUpper(_ ports.BuildContext, raw map[string]any) (ports.Transformer, error) {
	f, _ := raw["field"].(string)
	if f == "" {
		return nil, errors.New("field required")
	}
	return upper{field: f}, nil
}

func TestRegisterAndBuild(t *testing.T) {
	r := registry.New[ports.Transformer]("transform")
	if err := r.Register("upper", newUpper); err != nil {
		t.Fatal(err)
	}
	tr, err := r.Build("upper", ports.BuildContext{}, map[string]any{"field": "name"})
	if err != nil {
		t.Fatal(err)
	}
	out, _ := tr.Transform(context.Background(), []domain.Record{{"name": "abc"}})
	if out[0]["name"] != "ABC" {
		t.Fatalf("got %v", out[0]["name"])
	}
	if !r.Has("upper") || r.Has("lower") {
		t.Fatal("Has mismatch")
	}
}

func TestDuplicateAndInvalidRegistration(t *testing.T) {
	r := registry.New[ports.Transformer]("transform")
	r.MustRegister("upper", newUpper)
	if err := r.Register("upper", newUpper); err == nil {
		t.Fatal("expected duplicate error")
	}
	if err := r.Register("", newUpper); err == nil {
		t.Fatal("expected empty-name error")
	}
	if err := r.Register("x", nil); err == nil {
		t.Fatal("expected nil-factory error")
	}
}

func TestUnknownTypeListsRegistered(t *testing.T) {
	r := registry.New[ports.Transformer]("transform")
	r.MustRegister("b", newUpper)
	r.MustRegister("a", newUpper)
	_, err := r.Build("zzz", ports.BuildContext{}, nil)
	if err == nil || !strings.Contains(err.Error(), "[a b]") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestFactoryErrorIsWrapped(t *testing.T) {
	r := registry.New[ports.Transformer]("transform")
	r.MustRegister("upper", newUpper)
	_, err := r.Build("upper", ports.BuildContext{}, map[string]any{})
	if err == nil || !strings.Contains(err.Error(), `transform "upper": field required`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestConcurrentAccess(t *testing.T) {
	r := registry.New[ports.Transformer]("transform")
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(2)
		go func() { defer wg.Done(); _ = r.Register(string(rune('a'+i%26))+"x", newUpper) }()
		go func() { defer wg.Done(); _ = r.Names(); _ = r.Has("ax") }()
	}
	wg.Wait()
	if len(r.Names()) != 26 {
		t.Fatalf("got %d names", len(r.Names()))
	}
}
