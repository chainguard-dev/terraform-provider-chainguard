/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import "testing"

// TestValidTierValue checks the tier names an image repo accepts. The names
// come from the sdk's CatalogTier enum, so a tier the sdk does not know is
// refused at plan time.
func TestValidTierValue(t *testing.T) {
	for _, tier := range []string{"APPLICATION", "BASE", "PRODUCT_UTILITY"} {
		if err := validTierValue(tier); err != nil {
			t.Errorf("validTierValue(%q) = %v, want nil", tier, err)
		}
	}
	for _, tier := range []string{"", "product_utility", "NOT_A_TIER"} {
		if err := validTierValue(tier); err == nil {
			t.Errorf("validTierValue(%q) = nil, want an error", tier)
		}
	}
}
