/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	retryMaxAttempts = 5
	retryMaxDelay    = 16 * time.Second

	// retryBudgetFailures is how many reads may fail on transient errors, with
	// no successful read between them, before a retryBudget is spent. A blip
	// that fails a read or two leaves retries on. A sustained outage spends the
	// budget as soon as the first concurrent reads fail.
	retryBudgetFailures = 3
)

// retryBaseDelay is the first backoff interval; later intervals double up to
// retryMaxDelay. It is a var (not const) so tests can set it to zero and drive
// the retry path without sleeping.
var retryBaseDelay = 2 * time.Second

// retryBudget stops retrying reads of one API while it keeps failing.
//
// Terraform keeps scheduling independent reads after one fails, so without a
// budget a sustained outage would cost every read the full backoff.
// Once retryBudgetFailures reads of the API have failed on transient errors
// with no successful read between them, its reads make one attempt. The next
// successful read restores retries.
//
// The zero value is an unspent budget. It is safe for concurrent use.
type retryBudget struct {
	// api is the budgetKey the budget belongs to, for logs.
	api string

	// failures counts reads that ended on a transient error since the last
	// successful read.
	failures atomic.Int64
}

// readBudgets holds the provider process's retryBudget for each API.
//
// An outage usually takes down one backend. A budget shared with a healthy API
// would be restored by that API's successful reads, so it would never stay
// spent.
var readBudgets retryBudgets

// retryBudgets maps budgetKey values to budgets. The zero value is empty and
// ready to use. It is safe for concurrent use.
type retryBudgets struct {
	mu      sync.Mutex
	budgets map[string]*retryBudget
}

// get returns the budget for key, creating it on first use.
func (bs *retryBudgets) get(key string) *retryBudget {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	b, ok := bs.budgets[key]
	if !ok {
		if bs.budgets == nil {
			bs.budgets = map[string]*retryBudget{}
		}
		b = &retryBudget{api: key}
		bs.budgets[key] = b
	}
	return b
}

// budgetKey names the API that serves req: the protobuf package of its
// message, such as chainguard.platform.iam.v2beta1. It returns "" for a req
// that isn't a protobuf message.
func budgetKey(req any) string {
	m, ok := req.(proto.Message)
	if !ok {
		return ""
	}
	return string(m.ProtoReflect().Descriptor().FullName().Parent())
}

// spent reports whether reads should stop retrying.
func (b *retryBudget) spent() bool {
	return b.failures.Load() >= retryBudgetFailures
}

// succeeded records a successful read. It reports whether that restored
// retries.
func (b *retryBudget) succeeded() bool {
	return b.failures.Swap(0) >= retryBudgetFailures
}

// failed records a read that ended on a transient error. It reports whether
// that spent the budget.
func (b *retryBudget) failed() bool {
	return b.failures.Add(1) == retryBudgetFailures
}

// isRetryable reports whether err is a transient, server-side gRPC failure
// where retrying an idempotent call may succeed.
//
// This intentionally covers only the codes the connection-level retry does
// NOT: go-grpc-kit wires a grpc_retry interceptor (see retryDialOption) that
// already retries codes.Unavailable and codes.ResourceExhausted on every RPC,
// so retrying them again here would just compound backoff. The codes below are
// the gap:
//   - codes.Unknown: a raw HTTP 5xx page from an upstream load balancer (not a
//     well-formed gRPC response) surfaces as Unknown — exactly how transient
//     500s from the identities API present.
//   - codes.Internal: Cloud Run / the gateway returns it for transient faults.
//   - codes.DeadlineExceeded, codes.Aborted: transient server-side conditions.
//
// These are deliberately retried here rather than added to the global dial
// interceptor: that interceptor retries every RPC including non-idempotent
// mutations, where re-issuing on an ambiguous Unknown/Internal is unsafe.
// withRetry wraps only reads, which are idempotent.
func isRetryable(err error) bool {
	// Require a genuine gRPC status: status.Code maps any non-status error to
	// codes.Unknown, which would make every plain error look retryable.
	s, ok := status.FromError(err)
	if !ok {
		return false
	}
	switch s.Code() {
	case codes.Unknown,
		codes.Internal,
		codes.DeadlineExceeded,
		codes.Aborted:
		return true
	default:
		return false
	}
}

// backoffDelay returns the wait before the retry following a zero-based attempt
// index: an exponential schedule (baseDelay, 2x, 4x, ...) capped at retryMaxDelay.
func backoffDelay(baseDelay time.Duration, attempt int) time.Duration {
	return min(baseDelay<<attempt, retryMaxDelay)
}

// withRetry invokes fn, retrying with exponential backoff (2s, 4s, 8s, 16s)
// while it returns a transient gRPC error (see isRetryable). It returns the
// first successful result, or the last error once attempts are exhausted or
// budget is spent. If ctx is cancelled during a backoff, the context error is
// returned.
//
// fn must be idempotent; only read-only / lookup calls should use this.
func withRetry[T any](ctx context.Context, operation string, budget *retryBudget, fn func(context.Context) (T, error)) (T, error) {
	return withRetryWithDelay(ctx, operation, retryBaseDelay, budget, fn)
}

// retryRead calls rpc with req through withRetry, against the readBudgets
// budget for req's API.
//
// It is the only caller of withRetry outside tests. rpc must be a read method,
// such as GetRole, of a Chainguard SDK client that an SDK constructor made.
// TestRetryBoundary enforces both. Accepting a closure would let a retry replay a write after
// an ambiguous error.
func retryRead[Req, Resp any](ctx context.Context, operation string, rpc func(context.Context, Req, ...grpc.CallOption) (Resp, error), req Req) (Resp, error) {
	return withRetry(ctx, operation, readBudgets.get(budgetKey(req)), func(ctx context.Context) (Resp, error) {
		return rpc(ctx, req)
	})
}

// withRetryWithDelay is withRetry with an injectable base delay so tests can
// exercise the retry loop without sleeping.
func withRetryWithDelay[T any](ctx context.Context, operation string, baseDelay time.Duration, budget *retryBudget, fn func(context.Context) (T, error)) (T, error) {
	var (
		result   T
		err      error
		attempts int
	)
	for attempt := range retryMaxAttempts {
		result, err = fn(ctx)
		attempts = attempt + 1
		if err == nil {
			if budget.succeeded() {
				tflog.Info(ctx, "a read succeeded, so reads of its API retry transient errors again", map[string]any{
					"operation": operation,
					"api":       budget.api,
				})
			}
			return result, nil
		}
		if !isRetryable(err) {
			return result, err
		}

		// A read that is already retrying stops once other reads spend the
		// budget. It checks before its backoff and again before its next RPC,
		// since the budget may be spent while it waits.
		if attempt == retryMaxAttempts-1 || budget.spent() {
			break
		}

		delay := backoffDelay(baseDelay, attempt)
		tflog.Debug(ctx, "retrying after transient error", map[string]any{
			"operation": operation,
			"attempt":   attempt + 1,
			"code":      status.Code(err).String(),
			"delay":     delay.String(),
		})

		// time.NewTimer (not time.After) so the timer is released promptly when
		// ctx is cancelled mid-backoff rather than lingering until it fires.
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
			// Continue to next attempt.
		case <-ctx.Done():
			timer.Stop()
			return result, ctx.Err()
		}
		if budget.spent() {
			break
		}
	}

	// If the context was cancelled or its deadline expired, prefer that error.
	// Otherwise a status that coincided with cancellation on the final attempt
	// would surface as a raw transient error, inconsistent with the ctx.Done()
	// branch of the select above, which returns ctx.Err() on earlier attempts.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return result, ctxErr
	}

	// The per-attempt retries above only log at DEBUG, so surface the failure.
	tflog.Warn(ctx, "giving up after transient errors", map[string]any{
		"operation": operation,
		"attempts":  attempts,
		"code":      status.Code(err).String(),
	})
	if budget.failed() {
		tflog.Warn(ctx, "reads of this API stop retrying transient errors until one succeeds", map[string]any{
			"operation":    operation,
			"api":          budget.api,
			"failed_reads": retryBudgetFailures,
		})
	}
	return result, err
}
