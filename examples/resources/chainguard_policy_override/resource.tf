# Let one vetted version of a package through the cooldown policy before its cooldown ends.
data "chainguard_policy" "npm_cooldown" {
  name                    = "cooldown"
  supported_resource_type = "libraries.chainguard.dev/NPMPackage@v1"
  policy_type             = "SYSTEM"
}

resource "chainguard_policy_override" "left_pad" {
  parent_id   = "my-org-uidp"
  policy_id   = data.chainguard_policy.npm_cooldown.id
  artifact_id = "pkg:npm/left-pad@1.3.0"
  reason      = "Security fix reviewed in SEC-1234"
  expires_at  = "2027-01-31T00:00:00Z"
}
