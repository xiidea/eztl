package sqlstore_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/adapters/store/sqlstore"
	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/testutil"
)

var ctx = context.Background()

func TestLeaseLifecycle(t *testing.T) {
	for _, s := range testutil.Stores(t) {
		t.Run(s.Name, func(t *testing.T) {
			st := s.Store
			l1, ok, err := st.Acquire(ctx, "pipeline:a", "pod-1", time.Minute)
			if err != nil || !ok || l1.Token != 1 {
				t.Fatalf("first acquire: %+v ok=%v err=%v", l1, ok, err)
			}
			if _, ok, _ := st.Acquire(ctx, "pipeline:a", "pod-2", time.Minute); ok {
				t.Fatal("live lease must not be stolen")
			}
			if err := st.Renew(ctx, l1, time.Minute); err != nil {
				t.Fatal(err)
			}
			if err := st.Release(ctx, l1); err != nil {
				t.Fatal(err)
			}
			l2, ok, err := st.Acquire(ctx, "pipeline:a", "pod-2", time.Minute)
			if err != nil || !ok || l2.Token != 2 {
				t.Fatalf("re-acquire after release: %+v ok=%v err=%v", l2, ok, err)
			}
			if err := st.Renew(ctx, l1, time.Minute); !errors.Is(err, domain.ErrLeaseLost) {
				t.Fatalf("stale renew must fail with ErrLeaseLost, got %v", err)
			}
			if err := st.Release(ctx, l1); err != nil { // stale release is a harmless no-op
				t.Fatal(err)
			}
			if _, ok, _ := st.Acquire(ctx, "pipeline:a", "pod-3", time.Minute); ok {
				t.Fatal("stale release must not free the new holder's lease")
			}
		})
	}
}

func TestLeaseExpiryAllowsTakeoverWithHigherToken(t *testing.T) {
	for _, s := range testutil.Stores(t) {
		t.Run(s.Name, func(t *testing.T) {
			st := s.Store
			l1, _, _ := st.Acquire(ctx, "pipeline:b", "pod-1", 150*time.Millisecond)
			time.Sleep(300 * time.Millisecond)
			l2, ok, err := st.Acquire(ctx, "pipeline:b", "pod-2", time.Minute)
			if err != nil || !ok || l2.Token <= l1.Token {
				t.Fatalf("takeover: %+v ok=%v err=%v", l2, ok, err)
			}
		})
	}
}

// Many goroutines (stand-ins for pods) race for the same lease: exactly one wins.
func TestConcurrentAcquireExactlyOneWinner(t *testing.T) {
	for _, s := range testutil.Stores(t) {
		t.Run(s.Name, func(t *testing.T) {
			for round := range 10 {
				name := fmt.Sprintf("pipeline:race-%d", round)
				var winners atomic.Int32
				var wg sync.WaitGroup
				start := make(chan struct{})
				for i := range 24 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						_, ok, err := s.Store.Acquire(ctx, name, fmt.Sprintf("pod-%d", i), time.Minute)
						if err != nil {
							t.Errorf("acquire: %v", err)
						}
						if ok {
							winners.Add(1)
						}
					}()
				}
				close(start)
				wg.Wait()
				if w := winners.Load(); w != 1 {
					t.Fatalf("round %d: %d winners", round, w)
				}
			}
		})
	}
}

func claim(t *testing.T, s testutil.NamedStore, key string, token int64, max int) (domain.Run, bool) {
	t.Helper()
	r, ok, err := s.Store.ClaimRun(ctx, domain.ClaimRequest{
		RunKey: key, PipelineID: "p", ScheduledAt: time.Unix(1700000000, 0), Owner: fmt.Sprint("pod-", token),
		FencingToken: token, MaxAttempts: max,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r, ok
}

func TestClaimSemantics(t *testing.T) {
	for _, s := range testutil.Stores(t) {
		t.Run(s.Name, func(t *testing.T) {
			st := s.Store
			lease := func() domain.Lease {
				l, ok, err := st.Acquire(ctx, domain.LeaseName("p"), "pod", time.Minute)
				if err != nil || !ok {
					t.Fatalf("acquire: ok=%v err=%v", ok, err)
				}
				return l
			}

			l1 := lease()
			r1, ok := claim(t, s, "p@1", l1.Token, 2)
			if !ok || r1.Attempt != 1 {
				t.Fatalf("first claim: %+v %v", r1, ok)
			}
			if _, ok := claim(t, s, "p@1", l1.Token, 2); ok {
				t.Fatal("same token must not claim twice")
			}
			// Fail it, with immediate retry allowed.
			if err := st.FinishRun(ctx, r1, domain.RunOutcome{Status: domain.StatusFailed, Error: "boom"}); err != nil {
				t.Fatal(err)
			}
			_ = st.Release(ctx, l1)

			l2 := lease()
			r2, ok := claim(t, s, "p@1", l2.Token, 2)
			if !ok || r2.Attempt != 2 {
				t.Fatalf("retry claim: %+v %v", r2, ok)
			}
			if err := st.FinishRun(ctx, r2, domain.RunOutcome{Status: domain.StatusFailed, Error: "boom"}); err != nil {
				t.Fatal(err)
			}
			_ = st.Release(ctx, l2)

			l3 := lease()
			if _, ok := claim(t, s, "p@1", l3.Token, 2); ok {
				t.Fatal("exhausted attempts must not be claimable")
			}
			got, found, _ := st.GetRun(ctx, "p@1")
			if !found || !got.Terminal(2) || got.LastError != "boom" {
				t.Fatalf("terminal run: %+v", got)
			}

			// Succeeded runs are never re-opened.
			r4, ok := claim(t, s, "p@2", l3.Token, 2)
			if !ok {
				t.Fatal("claim p@2")
			}
			if err := st.FinishRun(ctx, r4, domain.RunOutcome{Status: domain.StatusSucceeded, RecordsIn: 5, RecordsOut: 4}); err != nil {
				t.Fatal(err)
			}
			_ = st.Release(ctx, l3)
			l4 := lease()
			if _, ok := claim(t, s, "p@2", l4.Token, 99); ok {
				t.Fatal("succeeded run must never be re-claimed")
			}
			got, _, _ = st.GetRun(ctx, "p@2")
			if got.Status != domain.StatusSucceeded || got.RecordsOut != 4 {
				t.Fatalf("p@2: %+v", got)
			}

			// Interrupted runs are re-claimable without consuming an attempt.
			r5, _ := claim(t, s, "p@3", l4.Token, 1)
			if err := st.FinishRun(ctx, r5, domain.RunOutcome{Status: domain.StatusInterrupted}); err != nil {
				t.Fatal(err)
			}
			_ = st.Release(ctx, l4)
			l5 := lease()
			r6, ok := claim(t, s, "p@3", l5.Token, 1)
			if !ok || r6.Attempt != 1 {
				t.Fatalf("interrupted re-claim: %+v %v", r6, ok)
			}
		})
	}
}

func TestFailedRunRespectsNotBefore(t *testing.T) {
	for _, s := range testutil.Stores(t) {
		t.Run(s.Name, func(t *testing.T) {
			st := s.Store
			l1, _, _ := st.Acquire(ctx, domain.LeaseName("p"), "pod", time.Minute)
			r, _ := claim(t, s, "p@nb", l1.Token, 5)
			if err := st.FinishRun(ctx, r, domain.RunOutcome{Status: domain.StatusFailed, RetryAfter: time.Hour}); err != nil {
				t.Fatal(err)
			}
			_ = st.Release(ctx, l1)
			l2, _, _ := st.Acquire(ctx, domain.LeaseName("p"), "pod", time.Minute)
			if _, ok := claim(t, s, "p@nb", l2.Token, 5); ok {
				t.Fatal("claim must wait for not_before")
			}
		})
	}
}

// A zombie (old token) can neither checkpoint nor finalise once superseded.
func TestCheckpointAndFinishAreFenced(t *testing.T) {
	for _, s := range testutil.Stores(t) {
		t.Run(s.Name, func(t *testing.T) {
			st := s.Store
			l1, _, _ := st.Acquire(ctx, domain.LeaseName("p"), "zombie", 100*time.Millisecond)
			run1, _ := claim(t, s, "p@f", l1.Token, 3)
			if err := st.SaveCheckpoint(ctx, domain.Checkpoint{PipelineID: "p", RunKey: "p@f", Cursor: "10", FencingToken: l1.Token}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(250 * time.Millisecond) // zombie pauses (GC, partition) past TTL

			l2, ok, _ := st.Acquire(ctx, domain.LeaseName("p"), "pod-2", time.Minute)
			if !ok {
				t.Fatal("takeover failed")
			}
			if _, ok := claim(t, s, "p@f", l2.Token, 3); !ok {
				t.Fatal("new owner must claim the crashed run")
			}
			if err := st.SaveCheckpoint(ctx, domain.Checkpoint{PipelineID: "p", RunKey: "p@f", Cursor: "20", FencingToken: l2.Token}); err != nil {
				t.Fatal(err)
			}

			err := st.SaveCheckpoint(ctx, domain.Checkpoint{PipelineID: "p", RunKey: "p@f", Cursor: "999", FencingToken: l1.Token})
			if !errors.Is(err, domain.ErrFenced) {
				t.Fatalf("zombie checkpoint: want ErrFenced, got %v", err)
			}
			if err := st.FinishRun(ctx, run1, domain.RunOutcome{Status: domain.StatusSucceeded}); !errors.Is(err, domain.ErrFenced) {
				t.Fatalf("zombie finish: want ErrFenced, got %v", err)
			}
			cp, _, _ := st.LoadCheckpoint(ctx, "p")
			if cp.Cursor != "20" || cp.FencingToken != l2.Token {
				t.Fatalf("checkpoint overwritten by zombie: %+v", cp)
			}
			got, _, _ := st.GetRun(ctx, "p@f")
			if got.Status != domain.StatusRunning || got.FencingToken != l2.Token || got.Attempt != 2 {
				t.Fatalf("run: %+v", got)
			}
		})
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	for _, s := range testutil.Stores(t) {
		t.Run(s.Name, func(t *testing.T) {
			var wg sync.WaitGroup
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := s.Store.Migrate(ctx); err != nil {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
		})
	}
}

// Fresh databases migrated concurrently (pods starting together) end up with
// every migration applied exactly once.
func TestConcurrentMigrationsOnFreshDatabase(t *testing.T) {
	for _, s := range testutil.Stores(t) {
		t.Run(s.Name, func(t *testing.T) {
			fresh, err := sqlstore.New(s.DB, s.Dialect, fmt.Sprintf("m%d_", time.Now().UnixNano()%1_000_000))
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			for range 6 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := fresh.Migrate(ctx); err != nil {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			var n int
			if err := s.DB.QueryRow("SELECT COUNT(*) FROM " + fresh.Prefix() + "schema_migrations").Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != sqlstore.SchemaVersion() {
				t.Fatalf("applied %d migrations, want %d", n, sqlstore.SchemaVersion())
			}
		})
	}
}
