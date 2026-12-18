# A custom policy that bindings can parameterize.
resource "chainguard_policy" "max_age" {
  parent_id               = "my-org-uidp"
  name                    = "max image age"
  description             = "Deny images older than max_age_days."
  supported_resource_type = "registry.chainguard.dev/Repo@v1"
  expression              = file("${path.module}/max_age.rego")

  parameter_schemas = [{
    name        = "max_age_days"
    type        = "INTEGER"
    description = "The oldest an image may be, in days."
    default     = jsonencode(30)
    minimum     = 1
    maximum     = 365
  }]
}

resource "chainguard_policy_binding" "max_age" {
  parent_id  = "my-org-uidp"
  policy     = chainguard_policy.max_age.id
  mode       = "DRY_RUN"
  parameters = jsonencode({ max_age_days = 60 })
}
