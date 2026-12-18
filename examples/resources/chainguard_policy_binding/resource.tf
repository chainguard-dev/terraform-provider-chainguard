# Withhold npm and Python packages published in the last 14 days.
# A system policy has one version per resource type.
data "chainguard_policy" "cooldown" {
  for_each = toset(["NPMPackage", "PythonPackage"])

  name                    = "cooldown"
  supported_resource_type = "libraries.chainguard.dev/${each.key}@v1"
  policy_type             = "SYSTEM"
}

resource "chainguard_policy_binding" "cooldown" {
  for_each = data.chainguard_policy.cooldown

  parent_id = "my-org-uidp"
  policy    = each.value.id
  mode      = "ENFORCED"
  # data.chainguard_policy.cooldown[...].parameter_schemas lists the parameters.
  parameters = jsonencode({ days = 14 })
}

# Withhold specific npm packages. Try it out first: DRY_RUN records what the
# policy would withhold without withholding it.
data "chainguard_policy" "blocklist" {
  name                    = "blocklist"
  supported_resource_type = "libraries.chainguard.dev/NPMPackage@v1"
  policy_type             = "SYSTEM"
}

resource "chainguard_policy_binding" "blocklist" {
  parent_id = "my-org-uidp"
  policy    = data.chainguard_policy.blocklist.id
  mode      = "DRY_RUN"
  parameters = jsonencode({
    blocked_purls = ["pkg:npm/event-stream@3.3.6"]
  })
}
