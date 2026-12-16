package transform_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/adapters/transform"
	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/ports"
	"github.com/xiidea/eztl/internal/registry"
)

func build(t *testing.T, typ string, raw map[string]any) ports.Transformer {
	t.Helper()
	r := registry.New[ports.Transformer]("transform")
	transform.RegisterBuiltins(r)
	tr, err := r.Build(typ, ports.BuildContext{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func buildErr(typ string, raw map[string]any) error {
	r := registry.New[ports.Transformer]("transform")
	transform.RegisterBuiltins(r)
	_, err := r.Build(typ, ports.BuildContext{}, raw)
	return err
}

func run(t *testing.T, tr ports.Transformer, in ...domain.Record) []domain.Record {
	t.Helper()
	out, err := tr.Transform(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSelect(t *testing.T) {
	out := run(t, build(t, "select", map[string]any{"fields": []any{"id", "name"}}),
		domain.Record{"id": 1, "name": "a", "secret": "x"})
	if len(out[0]) != 2 || out[0]["secret"] != nil {
		t.Fatalf("got %v", out[0])
	}
	out = run(t, build(t, "select", map[string]any{"exclude": []any{"secret"}}),
		domain.Record{"id": 1, "secret": "x"})
	if _, ok := out[0]["secret"]; ok {
		t.Fatalf("got %v", out[0])
	}
	if buildErr("select", map[string]any{}) == nil || buildErr("select", map[string]any{"fields": []any{"a"}, "exclude": []any{"b"}}) == nil {
		t.Fatal("expected config errors")
	}
}

func TestRenameHandlesSwap(t *testing.T) {
	out := run(t, build(t, "rename", map[string]any{"mapping": map[string]any{"a": "b", "b": "a", "c": "d"}}),
		domain.Record{"a": 1, "b": 2, "c": 3})
	if out[0]["a"] != 2 || out[0]["b"] != 1 || out[0]["d"] != 3 || out[0]["c"] != nil {
		t.Fatalf("got %v", out[0])
	}
	if buildErr("rename", map[string]any{"mapping": map[string]any{"a": "x", "b": "x"}}) == nil {
		t.Fatal("expected collision error")
	}
}

func TestFilterAllAnyKeepDrop(t *testing.T) {
	recs := func() []domain.Record {
		return []domain.Record{
			{"id": 1, "status": "paid", "amount": 10.0},
			{"id": 2, "status": "paid", "amount": 500.0},
			{"id": 3, "status": "void", "amount": 900.0},
			{"id": 4, "status": nil, "amount": json.Number("42")},
		}
	}
	ids := func(rs []domain.Record) (out []any) {
		for _, r := range rs {
			out = append(out, r["id"])
		}
		return
	}
	all := build(t, "filter", map[string]any{"rules": []any{
		map[string]any{"field": "status", "op": "eq", "value": "paid"},
		map[string]any{"field": "amount", "op": "gte", "value": 100},
	}})
	if got := ids(run(t, all, recs()...)); len(got) != 1 || got[0] != 2 {
		t.Fatalf("all: %v", got)
	}
	anyF := build(t, "filter", map[string]any{"mode": "any", "rules": []any{
		map[string]any{"field": "status", "op": "in", "values": []any{"void"}},
		map[string]any{"field": "amount", "op": "lt", "value": 50},
	}})
	if got := ids(run(t, anyF, recs()...)); len(got) != 3 {
		t.Fatalf("any: %v", got)
	}
	drop := build(t, "filter", map[string]any{"action": "drop", "rules": []any{
		map[string]any{"field": "status", "op": "is_null"},
	}})
	if got := ids(run(t, drop, recs()...)); len(got) != 3 {
		t.Fatalf("drop: %v", got)
	}
	re := build(t, "filter", map[string]any{"rules": []any{map[string]any{"field": "status", "op": "regex", "value": "^p"}}})
	if got := ids(run(t, re, recs()...)); len(got) != 2 {
		t.Fatalf("regex: %v", got)
	}
	if buildErr("filter", map[string]any{"rules": []any{map[string]any{"field": "x", "op": "nope"}}}) == nil {
		t.Fatal("expected unknown-op error")
	}
}

func TestFilterTimeComparison(t *testing.T) {
	f := build(t, "filter", map[string]any{"rules": []any{
		map[string]any{"field": "ts", "op": "gt", "value": "2026-01-01T00:00:00Z"},
	}})
	out := run(t, f,
		domain.Record{"ts": time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)},
		domain.Record{"ts": time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)})
	if len(out) != 1 {
		t.Fatalf("got %d", len(out))
	}
}

func TestCastAndDefaults(t *testing.T) {
	c := build(t, "cast", map[string]any{"fields": map[string]any{
		"id":      map[string]any{"type": "int"},
		"amount":  map[string]any{"type": "float", "default": 0},
		"active":  map[string]any{"type": "bool", "default": false},
		"created": map[string]any{"type": "time"},
		"epoch":   map[string]any{"type": "time", "layout": "unix"},
		"code":    map[string]any{"type": "string"},
	}})
	out := run(t, c, domain.Record{"id": "42", "active": "true", "created": "2026-12-16T10:00:00Z", "epoch": int64(0), "code": 7})
	r := out[0]
	if r["id"] != int64(42) || r["amount"] != 0.0 || r["active"] != true || r["code"] != "7" {
		t.Fatalf("got %#v", r)
	}
	if ts, ok := r["created"].(time.Time); !ok || ts.Year() != 2026 {
		t.Fatalf("created=%v", r["created"])
	}
	if ts := r["epoch"].(time.Time); !ts.Equal(time.Unix(0, 0)) {
		t.Fatalf("epoch=%v", ts)
	}
}

func TestCastOnError(t *testing.T) {
	bad := domain.Record{"id": "abc"}
	failing := build(t, "cast", map[string]any{"fields": map[string]any{"id": map[string]any{"type": "int"}}})
	if _, err := failing.Transform(context.Background(), []domain.Record{bad.Clone()}); err == nil {
		t.Fatal("expected cast error")
	}
	skip := build(t, "cast", map[string]any{"on_error": "skip", "fields": map[string]any{"id": map[string]any{"type": "int"}}})
	if out := run(t, skip, bad.Clone(), domain.Record{"id": "1"}); len(out) != 1 || out[0]["id"] != int64(1) {
		t.Fatalf("skip: %v", out)
	}
	null := build(t, "cast", map[string]any{"on_error": "null", "fields": map[string]any{"id": map[string]any{"type": "int"}}})
	if out := run(t, null, bad.Clone()); out[0]["id"] != nil {
		t.Fatalf("null: %v", out)
	}
	if buildErr("cast", map[string]any{"fields": map[string]any{"x": map[string]any{"type": "uuid"}}}) == nil {
		t.Fatal("expected unknown type error")
	}
	if buildErr("cast", map[string]any{"fields": map[string]any{"x": map[string]any{"type": "int", "default": "nope"}}}) == nil {
		t.Fatal("expected bad default error")
	}
}

func TestMask(t *testing.T) {
	red := build(t, "mask", map[string]any{"fields": []any{"ssn"}})
	if out := run(t, red, domain.Record{"ssn": "123"}); out[0]["ssn"] != "****" {
		t.Fatalf("redact: %v", out)
	}
	hash := build(t, "mask", map[string]any{"fields": []any{"email"}, "strategy": "hash", "salt": "pepper"})
	a := run(t, hash, domain.Record{"email": "a@x.io"})[0]["email"].(string)
	b := run(t, hash, domain.Record{"email": "a@x.io"})[0]["email"].(string)
	if a != b || len(a) != 64 || strings.Contains(a, "@") {
		t.Fatalf("hash: %q %q", a, b)
	}
	part := build(t, "mask", map[string]any{"fields": []any{"card"}, "strategy": "partial", "keep_last": 4})
	if out := run(t, part, domain.Record{"card": "4111111111111111"}); out[0]["card"] != "************1111" {
		t.Fatalf("partial: %v", out)
	}
}

func TestChainComposition(t *testing.T) {
	chain := transform.Chain{
		build(t, "rename", map[string]any{"mapping": map[string]any{"amt": "amount"}}),
		build(t, "cast", map[string]any{"fields": map[string]any{"amount": map[string]any{"type": "float"}}}),
		build(t, "filter", map[string]any{"rules": []any{map[string]any{"field": "amount", "op": "gt", "value": 5}}}),
		build(t, "select", map[string]any{"fields": []any{"id", "amount"}}),
	}
	out, err := chain.Transform(context.Background(), []domain.Record{
		{"id": 1, "amt": "3.5", "x": 1},
		{"id": 2, "amt": "7.25", "x": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0]["id"] != 2 || out[0]["amount"] != 7.25 || len(out[0]) != 2 {
		t.Fatalf("got %v", out)
	}
	if out, _ := (transform.Chain{}).Transform(context.Background(), []domain.Record{{"a": 1}}); len(out) != 1 {
		t.Fatal("empty chain must be identity")
	}
}
