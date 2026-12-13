/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package retryguard holds call shapes for TestRetryBoundaryFixture. Each line
// that ends in a want comment must draw a finding containing the quoted text.
package retryguard

import (
	"context"
	"net/http"

	iamv2 "chainguard.dev/sdk/proto/chainguard/platform/iam/v2beta1"
	"google.golang.org/grpc"

	"github.com/chainguard-dev/terraform-provider-chainguard/internal/provider/testdata/retryguard/wrapper"
)

func withRetry[T any](ctx context.Context, _ string, fn func(context.Context) (T, error)) (T, error) {
	return fn(ctx)
}

func retryRead[Req, Resp any](ctx context.Context, op string, rpc func(context.Context, Req, ...grpc.CallOption) (Resp, error), req Req) (Resp, error) {
	return withRetry(ctx, op, func(ctx context.Context) (Resp, error) {
		return rpc(ctx, req)
	})
}

var (
	getRoleReq    = &iamv2.GetRoleRequest{}
	updateRoleReq = &iamv2.UpdateRoleRequest{}

	retryRole = retryRead[*iamv2.UpdateRoleRequest, *iamv2.Role] // want "as a value"
	retryAny  = withRetry[*iamv2.Role]                           // want "only retryRead"
)

type base struct{ c iamv2.Clients }

func lock() func() { return func() {} }

type wrapped struct{ base }

func (r *wrapped) Read(ctx context.Context) {
	unlock := lock()
	defer unlock()
	_, _ = retryRead(ctx, "get role", r.c.RolesService().GetRole, getRoleReq)
}

type localClient struct{ base }

func (r *localClient) Read(ctx context.Context) {
	roles := r.c.RolesService()
	_, _ = roles.GetRole(ctx, getRoleReq) // want "directly"
}

type clientParam struct{ base }

func (r *clientParam) Read(ctx context.Context) {
	getRole(ctx, r.c.RolesService())
}

func getRole(ctx context.Context, roles iamv2.RolesServiceClient) {
	_, _ = roles.GetRole(ctx, getRoleReq) // want "directly"
}

type retriedWrite struct{ base }

func (r *retriedWrite) Update(ctx context.Context) {
	_, _ = retryRead(ctx, "update role", r.c.RolesService().UpdateRole, updateRoleReq) // want "isn't an SDK read method"
}

type closureRPC struct{ base }

func (r *closureRPC) Read(ctx context.Context) {
	_, _ = retryRead(ctx, "get role", // want "isn't an SDK read method"
		func(ctx context.Context, _ *iamv2.GetRoleRequest, _ ...grpc.CallOption) (*iamv2.Role, error) {
			return r.c.RolesService().UpdateRole(ctx, updateRoleReq) // want "directly"
		}, getRoleReq)
}

type directRetry struct{ base }

func (r *directRetry) Read(ctx context.Context) {
	_, _ = withRetry(ctx, "get role", func(ctx context.Context) (*iamv2.Role, error) { // want "only retryRead"
		return nil, nil
	})
}

type aliases struct{ base }

func (r *aliases) Update(ctx context.Context) {
	_, _ = retryRole(ctx, "update role", r.c.RolesService().UpdateRole, updateRoleReq)
	_, _ = retryAny(ctx, "update role", func(ctx context.Context) (*iamv2.Role, error) {
		return r.c.RolesService().UpdateRole(ctx, updateRoleReq)
	})
	retry := retryRead[*iamv2.UpdateRoleRequest, *iamv2.Role] // want "as a value"
	_, _ = retry(ctx, "update role", r.c.RolesService().UpdateRole, updateRoleReq)
}

type shadowed struct{ base }

func (r *shadowed) Read(ctx context.Context) {
	retryRead := func(context.Context, string, func(context.Context, *iamv2.UpdateRoleRequest, ...grpc.CallOption) (*iamv2.Role, error), *iamv2.UpdateRoleRequest) {
	}
	retryRead(ctx, "update role", // want "function value"
		r.c.RolesService().UpdateRole, // want "method value"
		updateRoleReq)
}

type returnedMethod struct{ base }

func (r *returnedMethod) Read(ctx context.Context) {
	op := r.operation()
	_ = op(ctx)
}

func (r *returnedMethod) operation() func(context.Context) error { return r.update }

func (r *returnedMethod) update(ctx context.Context) error {
	_, err := r.c.RolesService().UpdateRole(ctx, updateRoleReq) // want "directly"
	return err
}

type methodValue struct{ base }

func (r *methodValue) Read(ctx context.Context) {
	get := r.c.RolesService().GetRole // want "method value"
	_, _ = get(ctx, getRoleReq)       // want "function value"
}

type importedWrapper struct{ base }

func (r *importedWrapper) Read(ctx context.Context) {
	w := wrapper.New(ctx, r.c.RolesService())                // want "can't classify"
	_ = w.Delete()                                           // want "can't classify"
	_, _ = retryRead(ctx, "get role", w.GetRole, getRoleReq) // want "isn't an SDK read method"
}

type unknownCall struct{ base }

func (r *unknownCall) Read(ctx context.Context) {
	_, _ = http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test", nil) // want "can't classify"
}
