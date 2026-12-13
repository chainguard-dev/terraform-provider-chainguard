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
	"google.golang.org/protobuf/types/known/emptypb"
)

func withRetry[T any](ctx context.Context, _ string, fn func(context.Context) (T, error)) (T, error) {
	return fn(ctx)
}

var getRoleReq = &iamv2.GetRoleRequest{}

type base struct{ c iamv2.Clients }

func lock() func() { return func() {} }

type wrapped struct{ base }

func (r *wrapped) Read(ctx context.Context) {
	unlock := lock()
	defer unlock()
	_, _ = withRetry(ctx, "get role", func(ctx context.Context) (*iamv2.Role, error) {
		return r.c.RolesService().GetRole(ctx, getRoleReq)
	})
}

type localClient struct{ base }

func (r *localClient) Read(ctx context.Context) {
	roles := r.c.RolesService()
	_, _ = roles.GetRole(ctx, getRoleReq) // want "outside withRetry"
}

type clientParam struct{ base }

func (r *clientParam) Read(ctx context.Context) {
	getRole(ctx, r.c.RolesService())
}

func getRole(ctx context.Context, roles iamv2.RolesServiceClient) {
	_, _ = roles.GetRole(ctx, getRoleReq) // want "outside withRetry"
}

type writeInRead struct{ base }

func (r *writeInRead) Read(ctx context.Context) {
	_, _ = withRetry(ctx, "update role", func(ctx context.Context) (*iamv2.Role, error) {
		return r.c.RolesService().UpdateRole(ctx, &iamv2.UpdateRoleRequest{}) // want "isn't a read"
	})
}

type writeInHelper struct{ base }

func (r *writeInHelper) Read(ctx context.Context) {
	_, _ = withRetry(ctx, "get role", func(ctx context.Context) (*iamv2.Role, error) {
		return r.update(ctx)
	})
}

func (r *writeInHelper) update(ctx context.Context) (*iamv2.Role, error) {
	return r.c.RolesService().UpdateRole(ctx, &iamv2.UpdateRoleRequest{}) // want "isn't a read"
}

type retriedDelete struct{ base }

func (r *retriedDelete) Delete(ctx context.Context) {
	_, _ = withRetry(ctx, "delete role", func(ctx context.Context) (*emptypb.Empty, error) {
		return r.c.RolesService().DeleteRole(ctx, &iamv2.DeleteRoleRequest{}) // want "isn't a read"
	})
}

type retryValue struct{ base }

func (r *retryValue) Update(ctx context.Context) {
	retry := withRetry[*iamv2.Role] // want "as a value"
	_, _ = retry(ctx, "update role", func(ctx context.Context) (*iamv2.Role, error) {
		return r.c.RolesService().UpdateRole(ctx, &iamv2.UpdateRoleRequest{})
	})
}

type shadowed struct{ base }

func (r *shadowed) Read(ctx context.Context) {
	withRetry := func(ctx context.Context, _ string, fn func(context.Context) (*iamv2.Role, error)) (*iamv2.Role, error) {
		return fn(ctx) // want "function value"
	}
	_, _ = withRetry(ctx, "get role", func(ctx context.Context) (*iamv2.Role, error) { // want "function value"
		return r.c.RolesService().GetRole(ctx, getRoleReq) // want "outside withRetry"
	})
}

type methodValue struct{ base }

func (r *methodValue) Read(ctx context.Context) {
	get := r.c.RolesService().GetRole // want "method value"
	_, _ = withRetry(ctx, "get role", func(ctx context.Context) (*iamv2.Role, error) {
		return get(ctx, getRoleReq) // want "function value"
	})
}

type namedCallback struct{ base }

func (r *namedCallback) Read(ctx context.Context) {
	_, _ = withRetry(ctx, "get role", r.get) // want "function literal"
}

func (r *namedCallback) get(ctx context.Context) (*iamv2.Role, error) {
	return r.c.RolesService().GetRole(ctx, getRoleReq)
}

type unknownCall struct{ base }

func (r *unknownCall) Read(ctx context.Context) {
	_, _ = http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test", nil) // want "can't classify"
}
