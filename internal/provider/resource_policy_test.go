/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"chainguard.dev/sdk/proto/platform"
)

const (
	// EnvAccLibraries opts in to the acceptance tests that need an
	// organization entitled to Chainguard Libraries.
	EnvAccLibraries = "TF_ACC_LIBRARIES"
	// EnvAccPolicyOverrides opts in to the acceptance tests that need an
	// organization whose plan includes policy exceptions.
	EnvAccPolicyOverrides = "TF_ACC_POLICY_OVERRIDES"
)

const testAccAllowAll = `package chainguard.policies

default allow = true
`

func TestAccResourcePolicy(t *testing.T) {
	parentID := os.Getenv(EnvAccGroupID)
	name := acctest.RandString(10)
	clients := testAccPlatformClient(t)

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: resource.ComposeTestCheckFunc(
			checkPolicyDestroy(clients),
			checkPolicyBindingDestroy(clients),
		),
		Steps: []resource.TestStep{
			{
				// No parameters: the API fills in the default, which must not
				// show as a change to parameters.
				Config: testAccResourcePolicy(parentID, name, "first", "DRY_RUN", "null"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("chainguard_policy.test", "parent_id", parentID),
					resource.TestCheckResourceAttr("chainguard_policy.test", "name", name),
					resource.TestCheckResourceAttr("chainguard_policy.test", "description", "first"),
					resource.TestCheckResourceAttr("chainguard_policy.test", "policy_type", "CUSTOM"),
					resource.TestCheckResourceAttr("chainguard_policy.test", "parameter_schemas.0.name", "max_age_days"),
					resource.TestCheckResourceAttrPair("data.chainguard_policy.test", "id", "chainguard_policy.test", "id"),
					resource.TestCheckResourceAttr("data.chainguard_policy.test", "policy_type", "CUSTOM"),
					resource.TestCheckResourceAttr("chainguard_policy_binding.test", "parent_id", parentID),
					resource.TestCheckResourceAttrPair("chainguard_policy_binding.test", "policy", "chainguard_policy.test", "id"),
					resource.TestCheckResourceAttr("chainguard_policy_binding.test", "mode", "DRY_RUN"),
					resource.TestCheckNoResourceAttr("chainguard_policy_binding.test", "parameters"),
					resource.TestCheckResourceAttr("chainguard_policy_binding.test", "resolved_parameters", `{"max_age_days":30}`),
					resource.TestCheckTypeSetElemAttr("chainguard_policy_binding.test", "resource_types.*", "registry.chainguard.dev/Repo"),
				),
			},
			{
				ResourceName:      "chainguard_policy.test",
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				ResourceName:      "chainguard_policy_binding.test",
				ImportState:       true,
				ImportStateVerify: true,
				// Import takes the API's parameters, defaults included.
				ImportStateVerifyIgnore: []string{"parameters"},
			},
			// Update the policy and the binding in place.
			{
				Config: testAccResourcePolicy(parentID, name, "second", "ENFORCED", "jsonencode({ max_age_days = 14 })"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("chainguard_policy.test", "description", "second"),
					resource.TestCheckResourceAttr("chainguard_policy_binding.test", "mode", "ENFORCED"),
					resource.TestCheckResourceAttr("chainguard_policy_binding.test", "resolved_parameters", `{"max_age_days":14}`),
				),
			},
		},
	})
}

func testAccResourcePolicy(parentID, name, description, mode, parameters string) string {
	const tmpl = `
resource "chainguard_policy" "test" {
  parent_id               = %q
  name                    = %q
  description             = %q
  supported_resource_type = "registry.chainguard.dev/Repo@v1"
  expression              = %q

  parameter_schemas = [{
    name    = "max_age_days"
    type    = "INTEGER"
    default = jsonencode(30)
    minimum = 1
    maximum = 365
  }]
}

data "chainguard_policy" "test" {
  name                    = chainguard_policy.test.name
  supported_resource_type = chainguard_policy.test.supported_resource_type
  parent_id               = chainguard_policy.test.parent_id
}

resource "chainguard_policy_binding" "test" {
  parent_id  = %q
  policy     = chainguard_policy.test.id
  mode       = %q
  parameters = %s
}
`
	return fmt.Sprintf(tmpl, parentID, name, description, testAccAllowAll, parentID, mode, parameters)
}

// TestAccResourcePolicyBinding_libraries binds Chainguard's system cooldown
// and blocklist policies for npm packages. Neither sets resource_types, and
// the blocklist's scoped package comes back percent-encoded.
func TestAccResourcePolicyBinding_libraries(t *testing.T) {
	if os.Getenv(EnvAccLibraries) == "" {
		t.Skipf("%s is not set; the organization may not be entitled to Chainguard Libraries", EnvAccLibraries)
	}
	parentID := os.Getenv(EnvAccGroupID)
	clients := testAccPlatformClient(t)

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkPolicyBindingDestroy(clients),
		Steps: []resource.TestStep{
			{
				Config: testAccLibrariesBinding(parentID, "DRY_RUN"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("data.chainguard_policy.cooldown", "policy_type", "SYSTEM"),
					resource.TestCheckResourceAttrPair("chainguard_policy_binding.cooldown", "policy", "data.chainguard_policy.cooldown", "id"),
					resource.TestCheckResourceAttr("chainguard_policy_binding.cooldown", "mode", "DRY_RUN"),
					resource.TestCheckTypeSetElemAttr("chainguard_policy_binding.cooldown", "resource_types.*", "libraries.chainguard.dev/NPMPackage"),
					resource.TestCheckResourceAttrSet("chainguard_policy_binding.cooldown", "resolved_parameters"),
					resource.TestCheckResourceAttr("chainguard_policy_binding.blocklist", "parameters", `{"blocked_purls":["pkg:npm/@angular/core"]}`),
				),
			},
			{
				Config: testAccLibrariesBinding(parentID, "ENFORCED"),
				Check:  resource.TestCheckResourceAttr("chainguard_policy_binding.cooldown", "mode", "ENFORCED"),
			},
		},
	})
}

func testAccLibrariesBinding(parentID, mode string) string {
	const tmpl = `
data "chainguard_policy" "cooldown" {
  name                    = "cooldown"
  supported_resource_type = "libraries.chainguard.dev/NPMPackage@v1"
  policy_type             = "SYSTEM"
}

resource "chainguard_policy_binding" "cooldown" {
  parent_id = %q
  policy    = data.chainguard_policy.cooldown.id
  mode      = %q
}

data "chainguard_policy" "blocklist" {
  name                    = "blocklist"
  supported_resource_type = "libraries.chainguard.dev/NPMPackage@v1"
  policy_type             = "SYSTEM"
}

resource "chainguard_policy_binding" "blocklist" {
  parent_id  = %q
  policy     = data.chainguard_policy.blocklist.id
  mode       = "DRY_RUN"
  parameters = jsonencode({ blocked_purls = ["pkg:npm/@angular/core"] })
}
`
	return fmt.Sprintf(tmpl, parentID, mode, parentID)
}

func TestAccResourcePolicyOverride(t *testing.T) {
	if os.Getenv(EnvAccPolicyOverrides) == "" {
		t.Skipf("%s is not set; the organization's plan may not include policy exceptions", EnvAccPolicyOverrides)
	}
	parentID := os.Getenv(EnvAccGroupID)
	name := acctest.RandString(10)
	clients := testAccPlatformClient(t)
	expires := time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkPolicyDestroy(clients),
		Steps: []resource.TestStep{
			{
				Config: testAccPolicyOverride(parentID, name, "vetted", fmt.Sprintf("%q", expires)),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrPair("chainguard_policy_override.test", "policy_id", "chainguard_policy.test", "id"),
					resource.TestCheckResourceAttr("chainguard_policy_override.test", "reason", "vetted"),
					resource.TestCheckResourceAttr("chainguard_policy_override.test", "expires_at", expires),
					resource.TestCheckResourceAttrSet("chainguard_policy_override.test", "created_by"),
				),
			},
			{
				ResourceName:      "chainguard_policy_override.test",
				ImportState:       true,
				ImportStateVerify: true,
			},
			// Change the reason and make it permanent in place.
			{
				Config: testAccPolicyOverride(parentID, name, "re-vetted", "null"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("chainguard_policy_override.test", "reason", "re-vetted"),
					resource.TestCheckNoResourceAttr("chainguard_policy_override.test", "expires_at"),
				),
			},
		},
	})
}

func testAccPolicyOverride(parentID, name, reason, expiresAt string) string {
	const tmpl = `
resource "chainguard_policy" "test" {
  parent_id               = %q
  name                    = %q
  supported_resource_type = "registry.chainguard.dev/Repo@v1"
  expression              = %q
}

resource "chainguard_policy_override" "test" {
  parent_id   = %q
  policy_id   = chainguard_policy.test.id
  artifact_id = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
  reason      = %q
  expires_at  = %s
}
`
	return fmt.Sprintf(tmpl, parentID, name, testAccAllowAll, parentID, reason, expiresAt)
}

// checkPolicyDestroy verifies the policy resources were deleted.
func checkPolicyDestroy(clients platform.Clients) func(*terraform.State) error {
	return func(s *terraform.State) error {
		if clients == nil {
			return nil
		}
		ctx := context.Background()
		for _, rs := range s.RootModule().Resources {
			if rs.Type != "chainguard_policy" {
				continue
			}
			p, err := getPolicy(ctx, clients.Policies(), rs.Primary.ID)
			if err != nil {
				continue
			}
			if p != nil {
				return fmt.Errorf("policy %s still exists after destroy", rs.Primary.ID)
			}
		}
		return nil
	}
}

// checkPolicyBindingDestroy verifies the policy binding resources were deleted.
func checkPolicyBindingDestroy(clients platform.Clients) func(*terraform.State) error {
	return func(s *terraform.State) error {
		if clients == nil {
			return nil
		}
		ctx := context.Background()
		for _, rs := range s.RootModule().Resources {
			if rs.Type != "chainguard_policy_binding" {
				continue
			}
			b, err := getBinding(ctx, clients.Policies(), rs.Primary.ID)
			if err != nil {
				continue
			}
			if b != nil {
				return fmt.Errorf("policy binding %s still exists after destroy", rs.Primary.ID)
			}
		}
		return nil
	}
}
