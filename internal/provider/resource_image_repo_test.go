/*
Copyright 2023 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

type testRepo struct {
	parentID           string
	name               string
	bundles            string
	readme             string
	tier               string
	aliases            string
	activeTags         string
	deletionProtection string
}

func TestImageRepo(t *testing.T) {
	clients := testAccPlatformClient(t)
	parentID := os.Getenv("TF_ACC_GROUP_ID")
	name := acctest.RandString(10)

	original := testRepo{
		parentID: parentID,
		name:     name,
	}

	// Add bundles and readme and aliases and active_tags
	update1 := testRepo{
		parentID:   parentID,
		name:       name,
		bundles:    `["application", "base", "fips"]`,
		readme:     "# hello",
		tier:       "APPLICATION",
		aliases:    `["image:1", "image:2", "image:latest"]`,
		activeTags: `["tag1", "tag2", "tag3"]`,
	}

	// Modify bundles and readme and aliases and active_tags
	update2 := testRepo{
		parentID:   parentID,
		name:       name,
		bundles:    `["byol", "base", "featured"]`,
		readme:     "# goodbye",
		tier:       "BASE",
		aliases:    `["image:97", "image:98", "image:99"]`,
		activeTags: `["tag4", "tag5", "tag6"]`,
	}

	// Unlock deletion so the framework's final destroy can succeed.
	unprotected := update2
	unprotected.deletionProtection = "false"

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkImageRepoDestroy(clients),
		Steps: []resource.TestStep{
			// Create and Read testing.
			{
				Config: testImageRepo(original),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `parent_id`, parentID),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `name`, name),
					resource.TestCheckNoResourceAttr(`chainguard_image_repo.example`, `bundles`),
					resource.TestCheckNoResourceAttr(`chainguard_image_repo.example`, `readme`),
					resource.TestCheckNoResourceAttr(`chainguard_image_repo.example`, `tier`),
					resource.TestCheckNoResourceAttr(`chainguard_image_repo.example`, `aliases`),
					resource.TestCheckNoResourceAttr(`chainguard_image_repo.example`, `active_tags`),
				),
			},

			// ImportState testing.
			{
				ResourceName:      "chainguard_image_repo.example",
				ImportState:       true,
				ImportStateVerify: true,
			},

			// Update and Read testing. (1)
			{
				Config: testImageRepo(update1),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `parent_id`, parentID),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `name`, name),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `bundles.0`, "application"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `bundles.1`, "base"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `bundles.2`, "fips"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `readme`, "# hello"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `tier`, "APPLICATION"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `aliases.0`, "image:1"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `aliases.1`, "image:2"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `aliases.2`, "image:latest"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `active_tags.0`, "tag1"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `active_tags.1`, "tag2"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `active_tags.2`, "tag3"),
				),
			},

			// Update and Read testing. (2)
			{
				Config: testImageRepo(update2),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `parent_id`, parentID),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `name`, name),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `bundles.0`, "byol"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `bundles.1`, "base"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `bundles.2`, "featured"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `readme`, "# goodbye"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `tier`, "BASE"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `aliases.0`, "image:97"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `aliases.1`, "image:98"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `aliases.2`, "image:99"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `active_tags.0`, "tag4"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `active_tags.1`, "tag5"),
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `active_tags.2`, "tag6"),
				),
			},

			// Destroy while deletion_protection is unset (null): protected by default.
			{
				Config:      testImageRepo(update2),
				Destroy:     true,
				ExpectError: regexp.MustCompile(`image repo protected from deletion`),
			},

			// Apply deletion_protection = false to unlock deletion. The
			// framework's automatic final destroy plus CheckDestroy proves
			// the repo is then really deleted.
			{
				Config: testImageRepo(unprotected),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(`chainguard_image_repo.example`, `deletion_protection`, "false"),
				),
			},
		},
	})
}

func TestImageRepo_InvalidParentID(t *testing.T) {
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: `
resource "chainguard_image_repo" "bad" {
  parent_id = "not-a-valid-uidp"
  name      = "test"
}
`,
				ExpectError: regexp.MustCompile(`valid UIDP`),
			},
		},
	})
}

func testImageRepo(repo testRepo) string {
	const tmpl = `
resource "chainguard_image_repo" "example" {
  parent_id = %q
  name      = %q
  %s
  %s
  %s
  %s
  %s
  %s
}
`
	var bundlesLine string
	if repo.bundles != "" {
		bundlesLine = fmt.Sprintf("bundles = %s", repo.bundles)
	}

	var readmeLine string
	if repo.readme != "" {
		readmeLine = fmt.Sprintf("readme = %q", repo.readme)
	}

	var tierLine string
	if repo.tier != "" {
		tierLine = fmt.Sprintf("tier = %q", repo.tier)
	}

	var aliasesLine string
	if repo.aliases != "" {
		aliasesLine = fmt.Sprintf("aliases = %s", repo.aliases)
	}

	var activeTagsLine string
	if repo.activeTags != "" {
		activeTagsLine = fmt.Sprintf("active_tags = %s", repo.activeTags)
	}

	var deletionProtectionLine string
	if repo.deletionProtection != "" {
		deletionProtectionLine = fmt.Sprintf("deletion_protection = %s", repo.deletionProtection)
	}

	return fmt.Sprintf(tmpl, repo.parentID, repo.name, bundlesLine, readmeLine, tierLine, aliasesLine, activeTagsLine, deletionProtectionLine)
}

func TestLockRepo_SameKeySerializes(t *testing.T) {
	var counter atomic.Int32

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			unlock := lockRepo("same-key")
			defer unlock()

			// If the lock works, only one goroutine is in this section at a time.
			cur := counter.Add(1)
			if cur != 1 {
				t.Errorf("expected exclusive access, got %d concurrent holders", cur)
			}
			time.Sleep(time.Millisecond)
			counter.Add(-1)
		})
	}
	wg.Wait()
}

func TestLockRepo_DifferentKeysConcurrent(t *testing.T) {
	// Two different keys should not block each other.
	unlock1 := lockRepo("key-a")

	done := make(chan struct{})
	go func() {
		unlock2 := lockRepo("key-b")
		unlock2()
		close(done)
	}()

	select {
	case <-done:
		// key-b acquired while key-a held — correct.
	case <-time.After(time.Second):
		t.Fatal("different keys blocked each other")
	}
	unlock1()
}

func TestLockRepo_CleansUpEntries(t *testing.T) {
	unlock := lockRepo("ephemeral-key")
	unlock()

	repoLocks.Lock()
	_, exists := repoLocks.refs["ephemeral-key"]
	repoLocks.Unlock()

	if exists {
		t.Error("expected map entry to be cleaned up after unlock")
	}
}

func TestImageRepo_ModifyPlan(t *testing.T) {
	const (
		repoID    = "parent/repo"
		oldParent = "parent"
		newParent = "other"
	)
	protectedSummary := "image repo protected from deletion"
	permanentSummary := "image repo deletion is permanent"

	tests := []struct {
		name        string
		state       map[string]any // nil means the resource does not exist yet
		plan        map[string]any // nil means the resource is being destroyed
		wantSummary string         // empty means no diagnostics
		wantDetail  []string       // substrings the warning detail must contain
		denyDetail  []string       // substrings the warning detail must not contain
	}{{
		name:  "create",
		plan:  map[string]any{"parent_id": oldParent},
		state: nil,
	}, {
		name:        "destroy with protection unset",
		state:       map[string]any{"id": repoID, "parent_id": oldParent},
		wantSummary: protectedSummary,
		wantDetail:  []string{"This plan destroys image repo"},
	}, {
		name:        "destroy with protection true",
		state:       map[string]any{"id": repoID, "parent_id": oldParent, "deletion_protection": true},
		wantSummary: protectedSummary,
		wantDetail:  []string{"This plan destroys image repo"},
	}, {
		name:        "destroy with protection false",
		state:       map[string]any{"id": repoID, "parent_id": oldParent, "deletion_protection": false},
		wantSummary: permanentSummary,
		wantDetail:  []string{"This plan destroys image repo"},
	}, {
		name:  "in-place update",
		state: map[string]any{"id": repoID, "parent_id": oldParent},
		plan:  map[string]any{"id": repoID, "parent_id": oldParent, "deletion_protection": false},
	}, {
		name:        "replace with protection unset",
		state:       map[string]any{"id": repoID, "parent_id": oldParent},
		plan:        map[string]any{"id": repoID, "parent_id": newParent},
		wantSummary: protectedSummary,
		wantDetail:  []string{"This plan replaces image repo"},
	}, {
		name:        "replace with protection false",
		state:       map[string]any{"id": repoID, "parent_id": oldParent, "deletion_protection": false},
		plan:        map[string]any{"id": repoID, "parent_id": newParent, "deletion_protection": false},
		wantSummary: permanentSummary,
		wantDetail:  []string{"This plan replaces image repo"},
		denyDetail:  []string{"read from Terraform state"},
	}, {
		name:        "replace with unknown parent",
		state:       map[string]any{"id": repoID, "parent_id": oldParent},
		plan:        map[string]any{"id": repoID, "parent_id": types.StringUnknown()},
		wantSummary: protectedSummary,
		wantDetail:  []string{"This plan replaces image repo"},
	}, {
		name:        "replace while turning protection back on",
		state:       map[string]any{"id": repoID, "parent_id": oldParent, "deletion_protection": false},
		plan:        map[string]any{"id": repoID, "parent_id": newParent},
		wantSummary: permanentSummary,
		wantDetail:  []string{"This plan replaces image repo", "read from Terraform state"},
	}}

	ctx := context.Background()
	r := &imageRepoResource{}
	var schemaResp fwresource.SchemaResponse
	r.Schema(ctx, fwresource.SchemaRequest{}, &schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("Schema: %v", schemaResp.Diagnostics)
	}
	s := schemaResp.Schema
	objType, ok := s.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatalf("schema type: got %T, want tftypes.Object", s.Type().TerraformType(ctx))
	}
	nullRaw := tftypes.NewValue(objType, nil)

	// build returns a value with every attribute null except those in attrs.
	build := func(t *testing.T, attrs map[string]any) tftypes.Value {
		t.Helper()
		if attrs == nil {
			return nullRaw
		}
		vals := make(map[string]tftypes.Value, len(objType.AttributeTypes))
		for name, at := range objType.AttributeTypes {
			vals[name] = tftypes.NewValue(at, nil)
		}
		st := tfsdk.State{Schema: s, Raw: tftypes.NewValue(objType, vals)}
		for k, v := range attrs {
			if d := st.SetAttribute(ctx, path.Root(k), v); d.HasError() {
				t.Fatalf("SetAttribute(%s): %v", k, d)
			}
		}
		return st.Raw
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := fwresource.ModifyPlanRequest{
				State: tfsdk.State{Schema: s, Raw: build(t, tt.state)},
				Plan:  tfsdk.Plan{Schema: s, Raw: build(t, tt.plan)},
			}
			resp := fwresource.ModifyPlanResponse{Plan: tfsdk.Plan{Schema: s, Raw: req.Plan.Raw}}
			r.ModifyPlan(ctx, req, &resp)

			if resp.Diagnostics.ErrorsCount() > 0 {
				t.Fatalf("ModifyPlan returned errors: %v", resp.Diagnostics)
			}
			if tt.wantSummary == "" {
				if len(resp.Diagnostics) != 0 {
					t.Fatalf("ModifyPlan diagnostics: got %v, want none", resp.Diagnostics)
				}
				return
			}
			if len(resp.Diagnostics) != 1 || resp.Diagnostics[0].Summary() != tt.wantSummary {
				t.Fatalf("ModifyPlan diagnostics: got %v, want one warning %q", resp.Diagnostics, tt.wantSummary)
			}
			for _, want := range tt.wantDetail {
				if got := resp.Diagnostics[0].Detail(); !strings.Contains(got, want) {
					t.Errorf("ModifyPlan detail: got %q, want it to contain %q", got, want)
				}
			}
			for _, deny := range tt.denyDetail {
				if got := resp.Diagnostics[0].Detail(); strings.Contains(got, deny) {
					t.Errorf("ModifyPlan detail: got %q, want it not to contain %q", got, deny)
				}
			}
		})
	}
}

func TestImageRepo_DeleteProtected(t *testing.T) {
	ctx := context.Background()
	r := &imageRepoResource{} // no client: the guard must return before any API call
	var schemaResp fwresource.SchemaResponse
	r.Schema(ctx, fwresource.SchemaRequest{}, &schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("Schema: %v", schemaResp.Diagnostics)
	}
	s := schemaResp.Schema

	for _, tt := range []struct {
		name string
		prot types.Bool
	}{
		{name: "unset", prot: types.BoolNull()},
		{name: "true", prot: types.BoolValue(true)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			objType, ok := s.Type().TerraformType(ctx).(tftypes.Object)
			if !ok {
				t.Fatalf("schema type: got %T, want tftypes.Object", s.Type().TerraformType(ctx))
			}
			vals := make(map[string]tftypes.Value, len(objType.AttributeTypes))
			for name, at := range objType.AttributeTypes {
				vals[name] = tftypes.NewValue(at, nil)
			}
			state := tfsdk.State{Schema: s, Raw: tftypes.NewValue(objType, vals)}
			if d := state.SetAttribute(ctx, path.Root("id"), "parent/repo"); d.HasError() {
				t.Fatalf("SetAttribute(id): %v", d)
			}
			if d := state.SetAttribute(ctx, path.Root("deletion_protection"), tt.prot); d.HasError() {
				t.Fatalf("SetAttribute(deletion_protection): %v", d)
			}

			req := fwresource.DeleteRequest{State: state}
			resp := fwresource.DeleteResponse{State: state}
			r.Delete(ctx, req, &resp)

			if resp.Diagnostics.ErrorsCount() != 1 || resp.Diagnostics.Errors()[0].Summary() != "image repo protected from deletion" {
				t.Fatalf("Delete diagnostics: got %v, want one protection error", resp.Diagnostics)
			}
			if resp.State.Raw.IsNull() {
				t.Error("Delete removed the repo from state, want it kept")
			}
		})
	}
}
