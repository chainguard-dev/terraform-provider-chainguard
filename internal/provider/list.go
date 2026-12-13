/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"

	iamv2 "chainguard.dev/sdk/proto/chainguard/platform/iam/v2beta1"
	v2iter "chainguard.dev/sdk/proto/chainguard/platform/iter"
	regv2 "chainguard.dev/sdk/proto/chainguard/platform/registry/v2beta1"
)

// listRepos returns every repo that matches req. It retries each page on its
// own, so a transient failure on a later page doesn't fetch the earlier pages
// again.
func listRepos(ctx context.Context, c regv2.Clients, req *regv2.ListReposRequest) ([]*regv2.Repo, error) {
	return v2iter.All(v2iter.Paginate(ctx, req, "repos", func(ctx context.Context, r *regv2.ListReposRequest) ([]*regv2.Repo, string, error) {
		resp, err := withRetry(ctx, "list repos", func(ctx context.Context) (*regv2.ListReposResponse, error) {
			return c.ReposService().ListRepos(ctx, r)
		})
		if err != nil {
			return nil, "", err
		}
		return resp.GetRepos(), resp.GetNextPageToken(), nil
	}))
}

// listGroups returns every group that matches req, retrying each page on its
// own.
func listGroups(ctx context.Context, c iamv2.Clients, req *iamv2.ListGroupsRequest) ([]*iamv2.Group, error) {
	return v2iter.All(v2iter.Paginate(ctx, req, "groups", func(ctx context.Context, r *iamv2.ListGroupsRequest) ([]*iamv2.Group, string, error) {
		resp, err := withRetry(ctx, "list groups", func(ctx context.Context) (*iamv2.ListGroupsResponse, error) {
			return c.GroupsService().ListGroups(ctx, r)
		})
		if err != nil {
			return nil, "", err
		}
		return resp.GetGroups(), resp.GetNextPageToken(), nil
	}))
}

// listRoles returns every role that matches req, retrying each page on its
// own.
func listRoles(ctx context.Context, c iamv2.Clients, req *iamv2.ListRolesRequest) ([]*iamv2.Role, error) {
	return v2iter.All(v2iter.Paginate(ctx, req, "roles", func(ctx context.Context, r *iamv2.ListRolesRequest) ([]*iamv2.Role, string, error) {
		resp, err := withRetry(ctx, "list roles", func(ctx context.Context) (*iamv2.ListRolesResponse, error) {
			return c.RolesService().ListRoles(ctx, r)
		})
		if err != nil {
			return nil, "", err
		}
		return resp.GetRoles(), resp.GetNextPageToken(), nil
	}))
}
