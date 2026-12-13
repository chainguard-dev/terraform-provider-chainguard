/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package wrapper hides SDK writes behind methods that take no context, for
// TestRetryBoundaryFixture.
package wrapper

import (
	"context"

	iamv2 "chainguard.dev/sdk/proto/chainguard/platform/iam/v2beta1"
	"google.golang.org/grpc"
)

// Writer holds the context its methods use.
type Writer struct {
	ctx   context.Context
	roles iamv2.RolesServiceClient
}

func New(ctx context.Context, roles iamv2.RolesServiceClient) Writer {
	return Writer{ctx: ctx, roles: roles}
}

func (w Writer) Delete() error {
	_, err := w.roles.DeleteRole(w.ctx, &iamv2.DeleteRoleRequest{})
	return err
}

// GetRole has the shape of an SDK read but deletes the role.
func (w Writer) GetRole(ctx context.Context, _ *iamv2.GetRoleRequest, _ ...grpc.CallOption) (*iamv2.Role, error) {
	_, err := w.roles.DeleteRole(ctx, &iamv2.DeleteRoleRequest{})
	return nil, err
}
