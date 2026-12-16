package schedule_test

import (
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/schedule"
)

func mustParse(t *testing.T, cron string, iv time.Duration, tz string) schedule.Schedule {
	t.Helper()
	s, err := schedule.Parse(cron, iv, tz)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestCronSlotIsLatestFireTime(t *testing.T) {
	s := mustParse(t, "*/15 * * * *", 0, "")
	slot, ok := s.Slot(at("2026-12-16T10:37:12Z"), time.Hour)
	if !ok || !slot.Equal(at("2026-12-16T10:30:00Z")) {
		t.Fatalf("slot=%v ok=%v", slot, ok)
	}
	slot, _ = s.Slot(at("2026-12-16T10:45:00Z"), time.Hour)
	if !slot.Equal(at("2026-12-16T10:45:00Z")) {
		t.Fatalf("exact boundary: %v", slot)
	}
}

func TestCronMisfireGrace(t *testing.T) {
	s := mustParse(t, "0 2 * * *", 0, "")
	if _, ok := s.Slot(at("2026-12-16T02:20:00Z"), 10*time.Minute); ok {
		t.Fatal("slot older than grace must be skipped")
	}
	slot, ok := s.Slot(at("2026-12-16T02:05:00Z"), 10*time.Minute)
	if !ok || !slot.Equal(at("2026-12-16T02:00:00Z")) {
		t.Fatalf("slot=%v ok=%v", slot, ok)
	}
	slot, ok = s.Slot(at("2026-12-16T20:00:00Z"), 0) // grace 0 = unbounded lookback
	if !ok || !slot.Equal(at("2026-12-16T02:00:00Z")) {
		t.Fatalf("unbounded: slot=%v ok=%v", slot, ok)
	}
}

func TestCronTimezoneAndSeconds(t *testing.T) {
	s := mustParse(t, "0 9 * * *", 0, "Asia/Dhaka") // 09:00 +06 = 03:00Z
	slot, ok := s.Slot(at("2026-12-16T03:30:00Z"), time.Hour)
	if !ok || !slot.Equal(at("2026-12-16T03:00:00Z")) || slot.Location() != time.UTC {
		t.Fatalf("slot=%v ok=%v", slot, ok)
	}
	sec := mustParse(t, "*/10 * * * * *", 0, "")
	slot, _ = sec.Slot(at("2026-12-16T03:30:27.5Z"), time.Minute)
	if !slot.Equal(at("2026-12-16T03:30:20Z")) {
		t.Fatalf("seconds slot=%v", slot)
	}
}

func TestIntervalIsEpochAligned(t *testing.T) {
	s := mustParse(t, "", 5*time.Minute, "")
	a, _ := s.Slot(at("2026-12-16T10:07:59Z"), time.Hour)
	b, _ := s.Slot(at("2026-12-16T10:05:00.001Z"), time.Hour)
	if !a.Equal(at("2026-12-16T10:05:00Z")) || !a.Equal(b) {
		t.Fatalf("a=%v b=%v", a, b)
	}
	if _, ok := s.Slot(at("2026-12-16T10:09:00Z"), time.Minute); ok {
		t.Fatal("expected misfire skip")
	}
}

func TestSlotsAreDeterministicAcrossReplicas(t *testing.T) {
	// Two "pods" evaluating at slightly different instants agree on run keys.
	s := mustParse(t, "0 * * * *", 0, "")
	p1, _ := s.Slot(at("2026-12-16T10:00:00.010Z"), time.Hour)
	p2, _ := s.Slot(at("2026-12-16T10:00:04.900Z"), time.Hour)
	if domain.RunKey("orders", p1) != domain.RunKey("orders", p2) {
		t.Fatal("run keys differ")
	}
	if got := domain.RunKey("orders", p1); got != "orders@2026-12-16T10:00:00Z" {
		t.Fatalf("run key %q", got)
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		cron string
		iv   time.Duration
		tz   string
	}{
		{"", 0, ""},
		{"* * * * *", time.Minute, ""},
		{"not a cron", 0, ""},
		{"@every 1m", 0, ""},
		{"", 500 * time.Millisecond, ""},
		{"* * * * *", 0, "Mars/Olympus"},
	}
	for _, c := range cases {
		if _, err := schedule.Parse(c.cron, c.iv, c.tz); err == nil {
			t.Errorf("expected error for %+v", c)
		}
	}
}

func TestNext(t *testing.T) {
	cron := mustParse(t, "*/15 * * * *", 0, "")
	if got := cron.Next(at("2026-12-16T10:37:12Z")); !got.Equal(at("2026-12-16T10:45:00Z")) {
		t.Fatalf("cron next %v", got)
	}
	if got := cron.Next(at("2026-12-16T10:45:00Z")); !got.Equal(at("2026-12-16T11:00:00Z")) {
		t.Fatalf("cron next must be strictly after now: %v", got)
	}
	iv := mustParse(t, "", 5*time.Minute, "")
	if got := iv.Next(at("2026-12-16T10:05:00Z")); !got.Equal(at("2026-12-16T10:10:00Z")) {
		t.Fatalf("interval next %v", got)
	}
}
