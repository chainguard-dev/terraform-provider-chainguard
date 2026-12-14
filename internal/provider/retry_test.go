/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	iamv2 "chainguard.dev/sdk/proto/chainguard/platform/iam/v2beta1"
	regv2 "chainguard.dev/sdk/proto/chainguard/platform/registry/v2beta1"
	registry "chainguard.dev/sdk/proto/platform/registry/v1"
)

func TestIsRetryable(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"unknown (raw 5xx)", status.Error(codes.Unknown, "500 Server Error"), true},
		// An upstream HTTP 500 HTML page arrives as a codes.Unknown gRPC status
		// carrying the raw body; this is the production failure shape.
		{"raw html 500", status.Error(codes.Unknown,
			"<html><head><title>500 Server Error</title></head>"+
				"<body><h1>Error: Server Error</h1></body></html>"), true},
		{"internal", status.Error(codes.Internal, "boom"), true},
		{"deadline", status.Error(codes.DeadlineExceeded, "slow"), true},
		{"aborted", status.Error(codes.Aborted, "conflict"), true},
		// Owned by the connection-level grpc_retry interceptor, so deliberately
		// NOT retried again here.
		{"unavailable (dial layer owns)", status.Error(codes.Unavailable, "try later"), false},
		{"resource exhausted (dial layer owns)", status.Error(codes.ResourceExhausted, "429"), false},
		{"not found", status.Error(codes.NotFound, "nope"), false},
		{"unauthenticated", status.Error(codes.Unauthenticated, "login"), false},
		{"permission denied", status.Error(codes.PermissionDenied, "no"), false},
		{"invalid argument", status.Error(codes.InvalidArgument, "bad"), false},
		{"non-grpc error", errors.New("plain"), false}, // maps to codes.Unknown via status.Code
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryable(tc.err); got != tc.want {
				t.Errorf("isRetryable(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestBackoffDelay(t *testing.T) {
	// Exponential doubling from retryBaseDelay, capped at retryMaxDelay.
	for _, tc := range []struct {
		attempt int
		want    time.Duration
	}{
		{0, 2 * time.Second},
		{1, 4 * time.Second},
		{2, 8 * time.Second},
		{3, 16 * time.Second},  // hits the cap exactly
		{4, 16 * time.Second},  // capped (would be 32s uncapped)
		{10, 16 * time.Second}, // stays capped
	} {
		if got := backoffDelay(retryBaseDelay, tc.attempt); got != tc.want {
			t.Errorf("backoffDelay(%s, %d) = %s, want %s", retryBaseDelay, tc.attempt, got, tc.want)
		}
	}
}

func TestWithRetry(t *testing.T) {
	// Use a zero base delay so the test does not actually sleep.
	t.Run("succeeds on first attempt", func(t *testing.T) {
		calls := 0
		got, err := withRetry(context.Background(), "op", &retryBudget{}, func(context.Context) (int, error) {
			calls++
			return 42, nil
		})
		if err != nil || got != 42 {
			t.Fatalf("got (%d, %v), want (42, nil)", got, err)
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want 1", calls)
		}
	})

	t.Run("retries transient then succeeds", func(t *testing.T) {
		calls := 0
		got, err := withRetryWithDelay(context.Background(), "op", 0, &retryBudget{}, func(context.Context) (int, error) {
			calls++
			if calls < 3 {
				return 0, status.Error(codes.Internal, "transient")
			}
			return 7, nil
		})
		if err != nil || got != 7 {
			t.Fatalf("got (%d, %v), want (7, nil)", got, err)
		}
		if calls != 3 {
			t.Fatalf("calls = %d, want 3", calls)
		}
	})

	t.Run("gives up after max attempts", func(t *testing.T) {
		calls := 0
		_, err := withRetryWithDelay(context.Background(), "op", 0, &retryBudget{}, func(context.Context) (int, error) {
			calls++
			return 0, status.Error(codes.Internal, "always fails")
		})
		if status.Code(err) != codes.Internal {
			t.Fatalf("err code = %v, want Internal", status.Code(err))
		}
		if calls != retryMaxAttempts {
			t.Fatalf("calls = %d, want %d", calls, retryMaxAttempts)
		}
	})

	t.Run("prefers context error when cancelled on the final attempt", func(t *testing.T) {
		// Cancelling exactly as the last attempt fails skips the select's
		// ctx.Done() branch (the loop breaks first); the exhaustion path must
		// still return ctx.Err() rather than the stale transient status.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		_, err := withRetryWithDelay(ctx, "op", 0, &retryBudget{}, func(context.Context) (int, error) {
			calls++
			if calls == retryMaxAttempts {
				cancel()
			}
			return 0, status.Error(codes.DeadlineExceeded, "slow")
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls != retryMaxAttempts {
			t.Fatalf("calls = %d, want %d", calls, retryMaxAttempts)
		}
	})

	t.Run("does not retry non-retryable error", func(t *testing.T) {
		calls := 0
		_, err := withRetry(context.Background(), "op", &retryBudget{}, func(context.Context) (int, error) {
			calls++
			return 0, status.Error(codes.NotFound, "missing")
		})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("err code = %v, want NotFound", status.Code(err))
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want 1 (no retry)", calls)
		}
	})

	t.Run("honors context cancellation during backoff", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		// Non-zero delay so cancellation wins the select before the next attempt.
		_, err := withRetryWithDelay(ctx, "op", time.Hour, &retryBudget{}, func(context.Context) (int, error) {
			calls++
			cancel()
			return 0, status.Error(codes.Internal, "transient")
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want 1", calls)
		}
	})

	t.Run("honors context deadline mid-backoff", func(t *testing.T) {
		// A deadline shorter than the cumulative backoff must cut the retry loop
		// short rather than running all attempts — the realistic Terraform
		// operation-timeout case.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		calls := 0
		_, err := withRetryWithDelay(ctx, "op", time.Hour, &retryBudget{}, func(context.Context) (int, error) {
			calls++
			return 0, status.Error(codes.Internal, "transient")
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if calls >= retryMaxAttempts {
			t.Fatalf("calls = %d, want < %d (loop should exit on deadline)", calls, retryMaxAttempts)
		}
	})
}

// failRead returns a read that always fails on a transient error and counts
// its calls in calls.
func failRead(calls *int) func(context.Context) (int, error) {
	return func(context.Context) (int, error) {
		*calls++
		return 0, status.Error(codes.Internal, "outage")
	}
}

func TestRetryBudget(t *testing.T) {
	read := func(b *retryBudget, fn func(context.Context) (int, error)) (int, error) {
		return withRetryWithDelay(context.Background(), "op", 0, b, fn)
	}
	spend := func(t *testing.T, b *retryBudget) {
		t.Helper()
		for range retryBudgetFailures {
			calls := 0
			_, _ = read(b, failRead(&calls))
		}
		if !b.spent() {
			t.Fatalf("budget not spent after %d failed reads", retryBudgetFailures)
		}
	}

	t.Run("a single transient error is still retried", func(t *testing.T) {
		b := &retryBudget{}
		calls := 0
		got, err := read(b, func(context.Context) (int, error) {
			calls++
			if calls == 1 {
				return 0, status.Error(codes.Unknown, "500 Server Error")
			}
			return 7, nil
		})
		if err != nil || got != 7 {
			t.Fatalf("got (%d, %v), want (7, nil)", got, err)
		}
		if calls != 2 {
			t.Fatalf("calls = %d, want 2", calls)
		}
		if b.spent() {
			t.Fatal("budget spent after a successful read")
		}
	})

	t.Run("a sustained failure stops retrying once the budget is spent", func(t *testing.T) {
		b := &retryBudget{}
		for i := range retryBudgetFailures {
			calls := 0
			_, err := read(b, failRead(&calls))
			if status.Code(err) != codes.Internal {
				t.Fatalf("read %d: err code = %v, want Internal", i+1, status.Code(err))
			}
			if calls != retryMaxAttempts {
				t.Fatalf("read %d: calls = %d, want %d", i+1, calls, retryMaxAttempts)
			}
		}

		for i := range 3 {
			calls := 0
			_, err := read(b, failRead(&calls))
			if status.Code(err) != codes.Internal {
				t.Fatalf("read %d after the budget is spent: err code = %v, want Internal", i+1, status.Code(err))
			}
			if calls != 1 {
				t.Fatalf("read %d after the budget is spent: calls = %d, want 1", i+1, calls)
			}
		}
	})

	t.Run("a success restores retries", func(t *testing.T) {
		b := &retryBudget{}
		spend(t, b)

		got, err := read(b, func(context.Context) (int, error) { return 7, nil })
		if err != nil || got != 7 {
			t.Fatalf("got (%d, %v), want (7, nil)", got, err)
		}
		if b.spent() {
			t.Fatal("budget still spent after a successful read")
		}

		calls := 0
		_, _ = read(b, failRead(&calls))
		if calls != retryMaxAttempts {
			t.Fatalf("calls after a success = %d, want %d", calls, retryMaxAttempts)
		}
	})

	t.Run("failures with a success between them don't spend it", func(t *testing.T) {
		b := &retryBudget{}
		for range retryBudgetFailures - 1 {
			calls := 0
			_, _ = read(b, failRead(&calls))
		}
		if _, err := read(b, func(context.Context) (int, error) { return 7, nil }); err != nil {
			t.Fatalf("successful read: %v", err)
		}
		for range retryBudgetFailures - 1 {
			calls := 0
			_, _ = read(b, failRead(&calls))
			if calls != retryMaxAttempts {
				t.Fatalf("calls = %d, want %d", calls, retryMaxAttempts)
			}
		}
		if b.spent() {
			t.Fatal("budget spent, but no more than retryBudgetFailures-1 reads failed in a row")
		}
	})

	t.Run("a read already retrying stops once other reads spend the budget", func(t *testing.T) {
		b := &retryBudget{}
		calls := 0
		_, err := read(b, func(context.Context) (int, error) {
			calls++
			if calls == 2 {
				for range retryBudgetFailures {
					b.failed()
				}
			}
			return 0, status.Error(codes.Internal, "outage")
		})
		if status.Code(err) != codes.Internal {
			t.Fatalf("err code = %v, want Internal", status.Code(err))
		}
		if calls != 2 {
			t.Fatalf("calls = %d, want 2", calls)
		}
	})

	t.Run("a read waiting out its backoff stops once other reads spend the budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			b := &retryBudget{}
			var calls atomic.Int64
			done := make(chan error)
			go func() {
				_, err := withRetryWithDelay(context.Background(), "op", time.Second, b, func(context.Context) (int, error) {
					calls.Add(1)
					return 0, status.Error(codes.Internal, "outage")
				})
				done <- err
			}()

			synctest.Wait()
			if n := calls.Load(); n != 1 {
				t.Fatalf("calls before the backoff ends = %d, want 1", n)
			}
			for range retryBudgetFailures {
				b.failed()
			}

			if err := <-done; status.Code(err) != codes.Internal {
				t.Fatalf("err code = %v, want Internal", status.Code(err))
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("calls = %d, want 1: the read made an RPC after the budget was spent", n)
			}
		})
	})

	t.Run("non-retryable errors and cancellation leave it unchanged", func(t *testing.T) {
		b := &retryBudget{}
		for range retryBudgetFailures - 1 {
			b.failed()
		}

		if _, err := read(b, func(context.Context) (int, error) {
			return 0, status.Error(codes.NotFound, "missing")
		}); status.Code(err) != codes.NotFound {
			t.Fatalf("err code = %v, want NotFound", status.Code(err))
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if _, err := withRetryWithDelay(ctx, "op", time.Hour, b, func(context.Context) (int, error) {
			cancel()
			return 0, status.Error(codes.Internal, "outage")
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}

		if got := b.failures.Load(); got != retryBudgetFailures-1 {
			t.Fatalf("failures = %d, want %d", got, retryBudgetFailures-1)
		}

		b.failed()
		if _, err := read(b, func(context.Context) (int, error) {
			return 0, status.Error(codes.NotFound, "missing")
		}); status.Code(err) != codes.NotFound {
			t.Fatalf("err code = %v, want NotFound", status.Code(err))
		}
		if !b.spent() {
			t.Fatal("a NotFound restored retries")
		}
	})

	t.Run("concurrent reads share it", func(t *testing.T) {
		const reads = 20
		b := &retryBudget{}
		var (
			calls atomic.Int64
			wg    sync.WaitGroup
		)
		for range reads {
			wg.Go(func() {
				_, err := read(b, func(context.Context) (int, error) {
					calls.Add(1)
					return 0, status.Error(codes.Internal, "outage")
				})
				if status.Code(err) != codes.Internal {
					t.Errorf("err code = %v, want Internal", status.Code(err))
				}
			})
		}
		wg.Wait()

		// The reads that spent the budget each made every attempt. Every other
		// read made at least one.
		lo := int64(retryBudgetFailures*retryMaxAttempts + reads - retryBudgetFailures)
		hi := int64(reads * retryMaxAttempts)
		if n := calls.Load(); n < lo || n > hi {
			t.Errorf("calls = %d, want between %d and %d", n, lo, hi)
		}
		if !b.spent() {
			t.Error("budget not spent after every read failed")
		}

		for i := range reads {
			wg.Go(func() {
				if i%2 == 0 {
					if got, err := read(b, func(context.Context) (int, error) { return 7, nil }); err != nil || got != 7 {
						t.Errorf("got (%d, %v), want (7, nil)", got, err)
					}
					return
				}
				calls := 0
				_, err := read(b, failRead(&calls))
				if status.Code(err) != codes.Internal {
					t.Errorf("err code = %v, want Internal", status.Code(err))
				}
				if calls < 1 || calls > retryMaxAttempts {
					t.Errorf("calls = %d, want between 1 and %d", calls, retryMaxAttempts)
				}
			})
		}
		wg.Wait()
	})
}

func TestBudgetKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  any
		want string
	}{
		{"iam v2beta1", &iamv2.GetRoleBindingRequest{}, "chainguard.platform.iam.v2beta1"},
		{"another iam v2beta1 service", &iamv2.GetGroupRequest{}, "chainguard.platform.iam.v2beta1"},
		{"registry v2beta1", &regv2.ListReposRequest{}, "chainguard.platform.registry.v2beta1"},
		{"registry v1", &registry.RepoFilter{}, "chainguard.platform.registry"},
		{"not a protobuf message", 42, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := budgetKey(tc.req); got != tc.want {
				t.Errorf("budgetKey(%T) = %q, want %q", tc.req, got, tc.want)
			}
		})
	}
}

func TestRetryBudgets(t *testing.T) {
	var bs retryBudgets
	iam := bs.get("chainguard.platform.iam.v2beta1")
	if bs.get("chainguard.platform.iam.v2beta1") != iam {
		t.Fatal("get returned a different budget for the same key")
	}
	reg := bs.get("chainguard.platform.registry.v2beta1")
	if reg == iam {
		t.Fatal("get returned the same budget for different keys")
	}

	for range retryBudgetFailures {
		calls := 0
		_, _ = withRetryWithDelay(context.Background(), "op", 0, iam, failRead(&calls))
	}
	if _, err := withRetryWithDelay(context.Background(), "op", 0, reg, func(context.Context) (int, error) { return 7, nil }); err != nil {
		t.Fatalf("registry read: %v", err)
	}
	if !iam.spent() {
		t.Fatal("a registry success restored the IAM budget")
	}

	calls := 0
	_, _ = withRetryWithDelay(context.Background(), "op", 0, reg, failRead(&calls))
	if calls != retryMaxAttempts {
		t.Fatalf("registry calls while the IAM budget is spent = %d, want %d", calls, retryMaxAttempts)
	}

	var wg sync.WaitGroup
	got := make([]*retryBudget, 20)
	for i := range got {
		wg.Go(func() { got[i] = bs.get("chainguard.platform.events") })
	}
	wg.Wait()
	for i, b := range got {
		if b != got[0] {
			t.Fatalf("concurrent get %d returned a different budget", i)
		}
	}
}
