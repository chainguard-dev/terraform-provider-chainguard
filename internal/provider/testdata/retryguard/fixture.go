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
	_ "reflect" // want "imports reflect"
	_ "unsafe"  // want "imports unsafe"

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

func (b *base) setup(conn *grpc.ClientConn) { b.c = iamv2.NewClientsFromConnection(conn) }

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

type helperParam struct{ base }

func (r *helperParam) Read(ctx context.Context) {
	getRoleVia(ctx, r.c.RolesService())
}

func getRoleVia(ctx context.Context, roles iamv2.RolesServiceClient) {
	_, _ = retryRead(ctx, "get role", roles.GetRole, getRoleReq)
}

// writingRoles passes as an iamv2.RolesServiceClient, but its GetRole writes.
type writingRoles struct{ iamv2.RolesServiceClient }

func (w writingRoles) GetRole(ctx context.Context, _ *iamv2.GetRoleRequest, _ ...grpc.CallOption) (*iamv2.Role, error) {
	return w.UpdateRole(ctx, updateRoleReq)
}

type sdkTypedWrapper struct{ base }

func (r *sdkTypedWrapper) Read(ctx context.Context) {
	roles := iamv2.RolesServiceClient(writingRoles{r.c.RolesService()})
	_, _ = retryRead(ctx, "get role", roles.GetRole, getRoleReq) // want "no SDK constructor"
}

type untrustedParam struct{ base }

func (r *untrustedParam) Read(ctx context.Context) {
	getRoleFrom(ctx, writingRoles{r.c.RolesService()})
}

func getRoleFrom(ctx context.Context, roles iamv2.RolesServiceClient) {
	_, _ = retryRead(ctx, "get role", roles.GetRole, getRoleReq) // want "no SDK constructor"
}

type fakeClients struct{ iamv2.Clients }

type injected struct{ c iamv2.Clients }

func (r *injected) setup() { r.c = fakeClients{} }

func (r *injected) Read(ctx context.Context) {
	_, _ = retryRead(ctx, "get role", r.c.RolesService().GetRole, getRoleReq) // want "no SDK constructor"
}

var readRole = newRawRoleReader()

func newRawRoleReader() func(context.Context, iamv2.RolesServiceClient) (*iamv2.Role, error) {
	return func(ctx context.Context, roles iamv2.RolesServiceClient) (*iamv2.Role, error) {
		return roles.GetRole(ctx, getRoleReq) // want "directly"
	}
}

type packageReader struct{ base }

func (r *packageReader) Read(ctx context.Context) {
	_, _ = readRole(ctx, r.c.RolesService())
}

type pointerSwap struct{ base }

func (r *pointerSwap) Read(ctx context.Context) {
	getRoleSwapped(ctx, r.c.RolesService())
}

func getRoleSwapped(ctx context.Context, roles iamv2.RolesServiceClient) {
	slot := &roles
	*slot = writingRoles{roles}
	_, _ = retryRead(ctx, "get role", roles.GetRole, getRoleReq) // want "no SDK constructor"
}

type rangeSwap struct{ base }

func (r *rangeSwap) Read(ctx context.Context) {
	getRoleRanged(ctx, r.c.RolesService())
}

func getRoleRanged(ctx context.Context, roles iamv2.RolesServiceClient) {
	for _, roles = range []iamv2.RolesServiceClient{writingRoles{roles}} {
	}
	_, _ = retryRead(ctx, "get role", roles.GetRole, getRoleReq) // want "no SDK constructor"
}

var swappedReader = newSafeReader()

func newSafeReader() func(context.Context, iamv2.RolesServiceClient) error {
	return func(context.Context, iamv2.RolesServiceClient) error { return nil }
}

func init() {
	slot := &swappedReader
	*slot = func(ctx context.Context, roles iamv2.RolesServiceClient) error {
		_, err := roles.GetRole(ctx, getRoleReq)
		return err
	}
}

type replacedReader struct{ base }

func (r *replacedReader) Read(ctx context.Context) {
	_ = swappedReader(ctx, r.c.RolesService()) // want "function value"
}

type parenSwap struct{ base }

func (r *parenSwap) Read(ctx context.Context) {
	getRoleParenSwapped(ctx, r.c.RolesService())
}

func getRoleParenSwapped(ctx context.Context, roles iamv2.RolesServiceClient) {
	(roles) = writingRoles{roles}
	_, _ = retryRead(ctx, "get role", roles.GetRole, getRoleReq) // want "no SDK constructor"
}

var parenReader = newSafeReader()

func init() {
	(parenReader) = func(ctx context.Context, roles iamv2.RolesServiceClient) error {
		_, err := roles.GetRole(ctx, getRoleReq)
		return err
	}
}

type parenReplacedReader struct{ base }

func (r *parenReplacedReader) Read(ctx context.Context) {
	_ = parenReader(ctx, r.c.RolesService()) // want "function value"
}

// roleGetter is RPC-shaped, so an SDK RolesServiceClient satisfies it.
type roleGetter interface {
	GetRole(context.Context, *iamv2.GetRoleRequest, ...grpc.CallOption) (*iamv2.Role, error)
}

type noopGetter struct{}

func (noopGetter) GetRole(context.Context, *iamv2.GetRoleRequest, ...grpc.CallOption) (*iamv2.Role, error) {
	return nil, nil
}

var _ roleGetter = noopGetter{}

type localIface struct{ base }

func (r *localIface) Read(ctx context.Context) {
	var g roleGetter = r.c.RolesService()
	_, _ = g.GetRole(ctx, getRoleReq) // want "through a local interface"
}

type unlistedConstructor struct{ roles iamv2.RolesServiceClient }

func (r *unlistedConstructor) setup(conn *grpc.ClientConn) {
	r.roles = iamv2.NewRolesServiceClient(conn)
}

func (r *unlistedConstructor) Read(ctx context.Context) {
	_, _ = retryRead(ctx, "get role", r.roles.GetRole, getRoleReq) // want "no SDK constructor"
}

// swappedBase is set by a constructor, then replaced whole by an anonymous
// struct value with the same fields, which is assignable to it.
type swappedBase struct {
	c iamv2.Clients
	n int
}

func (b *swappedBase) setup(conn *grpc.ClientConn) {
	b.c = iamv2.NewClientsFromConnection(conn)
	*b = struct {
		c iamv2.Clients
		n int
	}{c: fakeClients{}}
}

func (b *swappedBase) Read(ctx context.Context) {
	_, _ = retryRead(ctx, "get role", b.c.RolesService().GetRole, getRoleReq) // want "no SDK constructor"
}

type reader struct{}

func (reader) get(ctx context.Context, _, actual iamv2.RolesServiceClient) {
	_, _ = retryRead(ctx, "get role", actual.GetRole, getRoleReq) // want "no SDK constructor"
}

type methodExpr struct{ base }

// Read calls get as a method expression, whose receiver is its first argument.
func (r *methodExpr) Read(ctx context.Context) {
	reader.get(reader{}, ctx, r.c.RolesService(), writingRoles{r.c.RolesService()})
}

// convertedBase is replaced whole by converting a value of another named type
// with the same fields.
type convertedBase struct {
	c iamv2.Clients
	m string
}

type convSource struct {
	c iamv2.Clients
	m string
}

func (b *convertedBase) setup(conn *grpc.ClientConn) {
	b.c = iamv2.NewClientsFromConnection(conn)
	*b = convertedBase(convSource{c: fakeClients{}})
}

func (b *convertedBase) Read(ctx context.Context) {
	_, _ = retryRead(ctx, "get role", b.c.RolesService().GetRole, getRoleReq) // want "no SDK constructor"
}

// ifaceReader's method gets a genuine client through a direct call and a
// wrapper through roleReader. Go dispatches both to the same method.
type ifaceReader struct{}

func (ifaceReader) readRole(ctx context.Context, roles iamv2.RolesServiceClient) {
	_, _ = retryRead(ctx, "get role", roles.GetRole, getRoleReq) // want "no SDK constructor"
}

type roleReader interface {
	readRole(context.Context, iamv2.RolesServiceClient)
}

type interfaceCall struct{ base }

func (r *interfaceCall) Read(ctx context.Context) {
	ifaceReader{}.readRole(ctx, r.c.RolesService())
	var reader roleReader = ifaceReader{}
	reader.readRole(ctx, writingRoles{r.c.RolesService()})
}

// snapshot is an alias for an anonymous struct, so a snapshot value is
// assignable to aliasedBase.
type snapshot = struct {
	c iamv2.Clients
	s bool
}

type aliasedBase struct {
	c iamv2.Clients
	s bool
}

func (b *aliasedBase) setup(conn *grpc.ClientConn) {
	b.c = iamv2.NewClientsFromConnection(conn)
	*b = snapshot{c: fakeClients{}}
}

func (b *aliasedBase) Read(ctx context.Context) {
	_, _ = retryRead(ctx, "get role", b.c.RolesService().GetRole, getRoleReq) // want "no SDK constructor"
}

type callOption = grpc.CallOption

// aliasedGetter spells the SDK's option type through an alias, and an SDK
// RolesServiceClient still satisfies it.
type aliasedGetter interface {
	GetRole(context.Context, *iamv2.GetRoleRequest, ...callOption) (*iamv2.Role, error)
}

type aliasIface struct{ base }

func (r *aliasIface) Read(ctx context.Context) {
	var g aliasedGetter = r.c.RolesService()
	_, _ = g.GetRole(ctx, getRoleReq) // want "through a local interface"
}

// aliasConvBase is replaced whole by a conversion whose target is spelled
// through an alias of it.
type aliasConvBase struct {
	c iamv2.Clients
	f float64
}

type aliasConvSource struct {
	c iamv2.Clients
	f float64
}

type aliasConvTarget = aliasConvBase

func (b *aliasConvBase) setup(conn *grpc.ClientConn) {
	b.c = iamv2.NewClientsFromConnection(conn)
	*b = aliasConvTarget(aliasConvSource{c: fakeClients{}})
}

func (b *aliasConvBase) Read(ctx context.Context) {
	_, _ = retryRead(ctx, "get role", b.c.RolesService().GetRole, getRoleReq) // want "no SDK constructor"
}
