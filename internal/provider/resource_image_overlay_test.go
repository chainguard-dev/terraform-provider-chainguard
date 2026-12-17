/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"fmt"
	"os"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

type testOverlay struct {
	orgName  string
	name     string
	packages string
	selector string
}

// skipUnlessRootGroupCapable skips tests whose config creates a throwaway
// organization, which requires ambient GHA credentials or an identity token
// (same gate as TestAccRootGroupResource). Overlays can only be created on an
// organization's root group, and the CI identity has no rights at the
// chainguard org root, so the overlay tests own a throwaway org instead.
func skipUnlessRootGroupCapable(t *testing.T) {
	t.Helper()
	if os.Getenv(EnvAccAmbient) == "" && os.Getenv("TF_CHAINGUARD_IDENTITY_TOKEN") == "" {
		t.Skip("TF_CHAINGUARD_IDENTITY_TOKEN or TF_ACC_AMBIENT required to create a throwaway org")
	}
}

func TestImageOverlay(t *testing.T) {
	skipUnlessRootGroupCapable(t)
	clients := testAccV2Client(t)
	orgName := acctest.RandString(10)
	name := acctest.RandString(10)

	original := testOverlay{
		orgName:  orgName,
		name:     name,
		packages: `["curl"]`,
		selector: `
    kind = "EXACT"
    tags = ["latest"]
`,
	}

	// Changing packages updates the overlay in place, so the binding
	// keeps pointing at the same overlay and is left alone.
	packagesUpdate := original
	packagesUpdate.packages = `["curl", "jq"]`

	// Changing the selector kind updates the binding in place.
	update := packagesUpdate
	update.selector = `
    kind = "VARIANT"
    variant_type = "DEV"
`
	var overlayID, bindingID string

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: resource.ComposeTestCheckFunc(
			checkImageOverlayDestroy(clients),
			checkImageOverlayBindingDestroy(clients),
		),
		Steps: []resource.TestStep{
			// Create and Read testing: repo, then overlay, then binding.
			{
				Config: testImageOverlay(original),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(`chainguard_image_overlay.example`, `name`, name),
					resource.TestCheckResourceAttrPair(
						`chainguard_image_overlay.example`, `parent_id`,
						`chainguard_group.overlay_org`, `id`),
					resource.TestCheckResourceAttr(`chainguard_image_overlay.example`, `packages.0`, "curl"),
					resource.TestCheckResourceAttrSet(`chainguard_image_overlay.example`, `id`),
					captureAttr(`chainguard_image_overlay.example`, `id`, &overlayID),
					captureAttr(`chainguard_image_overlay_binding.example`, `id`, &bindingID),
					resource.TestCheckResourceAttr(`chainguard_image_overlay_binding.example`, `tag_selector.kind`, "EXACT"),
					resource.TestCheckResourceAttr(`chainguard_image_overlay_binding.example`, `tag_selector.tags.0`, "latest"),
					resource.TestCheckResourceAttrPair(
						`chainguard_image_overlay_binding.example`, `overlay_id`,
						`chainguard_image_overlay.example`, `id`),
					resource.TestCheckResourceAttrPair(
						`chainguard_image_overlay_binding.example`, `repo_id`,
						`chainguard_image_repo.overlay_example`, `id`),
				),
			},
			// ImportState testing.
			{
				ResourceName:      "chainguard_image_overlay.example",
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				ResourceName:      "chainguard_image_overlay_binding.example",
				ImportState:       true,
				ImportStateVerify: true,
			},
			// In-place update testing: new packages update the overlay
			// without replacing it or touching its binding.
			{
				Config: testImageOverlay(packagesUpdate),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(`chainguard_image_overlay.example`, plancheck.ResourceActionUpdate),
						plancheck.ExpectResourceAction(`chainguard_image_overlay_binding.example`, plancheck.ResourceActionNoop),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(`chainguard_image_overlay.example`, `packages.0`, "curl"),
					resource.TestCheckResourceAttr(`chainguard_image_overlay.example`, `packages.1`, "jq"),
					resource.TestCheckResourceAttrPtr(`chainguard_image_overlay.example`, `id`, &overlayID),
					resource.TestCheckResourceAttrPtr(`chainguard_image_overlay_binding.example`, `id`, &bindingID),
				),
			},
			// In-place update testing: the new selector kind updates the
			// binding without replacing it; the overlay is unchanged.
			{
				Config: testImageOverlay(update),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(`chainguard_image_overlay.example`, plancheck.ResourceActionNoop),
						plancheck.ExpectResourceAction(`chainguard_image_overlay_binding.example`, plancheck.ResourceActionUpdate),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrPtr(`chainguard_image_overlay.example`, `id`, &overlayID),
					resource.TestCheckResourceAttrPtr(`chainguard_image_overlay_binding.example`, `id`, &bindingID),
					resource.TestCheckResourceAttr(`chainguard_image_overlay_binding.example`, `tag_selector.kind`, "VARIANT"),
					resource.TestCheckResourceAttr(`chainguard_image_overlay_binding.example`, `tag_selector.variant_type`, "DEV"),
					resource.TestCheckNoResourceAttr(`chainguard_image_overlay_binding.example`, `tag_selector.tags`),
				),
			},
		},
	})
}

// captureAttr records a resource attribute so a later step can assert
// it did not change.
func captureAttr(name, key string, dst *string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		rs, ok := s.RootModule().Resources[name]
		if !ok {
			return fmt.Errorf("resource %s not found in state", name)
		}
		*dst = rs.Primary.Attributes[key]
		return nil
	}
}

func testImageOverlay(o testOverlay) string {
	const tmpl = `
# Overlays can only be created on an organization's root group, so the test
# owns a throwaway org rather than using TF_ACC_GROUP_ID (a nested folder).
resource "chainguard_group" "overlay_org" {
  name        = %q
  description = "terraform-provider-chainguard TestImageOverlay"
}

# The binding needs a repo to attach to.
resource "chainguard_image_repo" "overlay_example" {
  parent_id = chainguard_group.overlay_org.id
  name      = %q

  # Lets the test's final destroy delete the repo.
  deletion_protection = false
}

resource "chainguard_image_overlay" "example" {
  parent_id = chainguard_group.overlay_org.id
  name      = %q
  packages  = %s
}

resource "chainguard_image_overlay_binding" "example" {
  repo_id    = chainguard_image_repo.overlay_example.id
  overlay_id = chainguard_image_overlay.example.id

  tag_selector {%s  }
}
`
	return fmt.Sprintf(tmpl, o.orgName, o.name, o.name, o.packages, o.selector)
}

func TestImageOverlayConfig(t *testing.T) {
	skipUnlessRootGroupCapable(t)
	clients := testAccV2Client(t)
	orgName := acctest.RandString(10)
	name := acctest.RandString(10)
	renamed := acctest.RandString(10)
	var overlayID string

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             checkImageOverlayDestroy(clients),
		Steps: []resource.TestStep{
			// Create and Read testing with a full config instead of packages.
			{
				Config: testImageOverlayConfig(orgName, name, "UTC"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(`chainguard_image_overlay.config_example`, `name`, name),
					resource.TestCheckResourceAttrPair(
						`chainguard_image_overlay.config_example`, `parent_id`,
						`chainguard_group.overlay_config_org`, `id`),
					resource.TestCheckResourceAttrSet(`chainguard_image_overlay.config_example`, `config`),
					resource.TestCheckNoResourceAttr(`chainguard_image_overlay.config_example`, `packages`),
					resource.TestCheckResourceAttrSet(`chainguard_image_overlay.config_example`, `id`),
					captureAttr(`chainguard_image_overlay.config_example`, `id`, &overlayID),
				),
			},
			// In-place update testing: a rename and a config change apply
			// together without replacing the overlay.
			{
				Config: testImageOverlayConfig(orgName, renamed, "Europe/Paris"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(`chainguard_image_overlay.config_example`, plancheck.ResourceActionUpdate),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(`chainguard_image_overlay.config_example`, `name`, renamed),
					resource.TestCheckResourceAttrPtr(`chainguard_image_overlay.config_example`, `id`, &overlayID),
				),
			},
			// ImportState testing. An imported overlay is packages-managed
			// until the practitioner's config says otherwise, so the
			// content attributes are excluded from verification.
			{
				ResourceName:            "chainguard_image_overlay.config_example",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"config", "packages"},
			},
		},
	})
}

func testImageOverlayConfig(orgName, name, tz string) string {
	const tmpl = `
# Overlays can only be created on an organization's root group, so the test
# owns a throwaway org rather than using TF_ACC_GROUP_ID (a nested folder).
resource "chainguard_group" "overlay_config_org" {
  name        = %q
  description = "terraform-provider-chainguard TestImageOverlayConfig"
}

resource "chainguard_image_overlay" "config_example" {
  parent_id = chainguard_group.overlay_config_org.id
  name      = %q
  config = jsonencode({
    contents = {
      packages = ["curl"]
    }
    environment = {
      TZ = %q
    }
    annotations = {
      "com.example/note" = "hi"
    }
  })
}
`
	return fmt.Sprintf(tmpl, orgName, name, tz)
}

func TestValidOverlayConfigValue(t *testing.T) {
	for _, c := range []struct {
		name    string
		config  string
		wantErr bool
	}{{
		name: "every customer-settable field",
		config: `{
			"contents": {
				"packages": ["curl"],
				"runtime_repositories": ["https://apk.example.com"],
				"runtime_keyring": [{"name": "mirror.rsa.pub", "content": "PEM"}]
			},
			"environment": {"TZ": "UTC"},
			"annotations": {"com.example/note": "hi"},
			"accounts": {"run_as": "65532", "users": [{"username": "app", "uid": 65532}], "groups": [{"groupname": "app", "gid": 65532}]},
			"certificates": {"additional": [{"name": "corp-ca", "content": "PEM"}]}
		}`,
	}, {
		name:    "unknown field rejected",
		config:  `{"entrypoint": {"command": "/bin/sh"}}`,
		wantErr: true,
	}, {
		name:    "malformed json rejected",
		config:  `{`,
		wantErr: true,
	}} {
		t.Run(c.name, func(t *testing.T) {
			err := validOverlayConfigValue(c.config)
			if gotErr := err != nil; gotErr != c.wantErr {
				t.Errorf("validOverlayConfigValue: got err = %v, want error = %t", err, c.wantErr)
			}
		})
	}
}
