# Look up Chainguard's cooldown policy for npm packages.
data "chainguard_policy" "npm_cooldown" {
  name                    = "cooldown"
  supported_resource_type = "libraries.chainguard.dev/NPMPackage@v1"
  policy_type             = "SYSTEM"
}

# The parameters a binding of the policy can set.
output "cooldown_parameters" {
  value = data.chainguard_policy.npm_cooldown.parameter_schemas
}
