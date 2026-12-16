/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"strings"
	"testing"

	platform "chainguard.dev/sdk/proto/platform"

	"github.com/chainguard-dev/terraform-provider-chainguard/internal/token"
)

// TestSetupClient_DoubleCheckSkipsWhenSet verifies that setupClient is a
// no-op when the client is already initialized (the double-check pattern).
func TestSetupClient_DoubleCheckSkipsWhenSet(t *testing.T) {
	fake := &fakeClients{}
	pd := &providerData{
		client: fake, // pre-set
	}

	// setupClient should return nil without changing the client.
	if err := pd.setupClient(t.Context()); err != nil {
		t.Fatalf("setupClient with pre-set client: %v", err)
	}
	if pd.client != fake {
		t.Fatal("client should not have been replaced")
	}
}

func TestSetupClientProxyAuthNeedsNoToken(t *testing.T) {
	pd := &providerData{consoleAPI: "https://console-api.enforce.dev", proxyAuth: true}
	if err := pd.setupClient(t.Context()); err != nil {
		t.Fatalf("setupClient with proxy authentication: %v", err)
	}
	t.Cleanup(func() {
		if pd.client != nil {
			_ = pd.client.Close()
		}
		if pd.clientV2 != nil {
			_ = pd.clientV2.Close()
		}
		if pd.clientV2GA != nil {
			_ = pd.clientV2GA.Close()
		}
	})
	if pd.client == nil || pd.clientV2 == nil || pd.clientV2GA == nil {
		t.Fatal("proxy authentication did not initialize every client")
	}
}

// TestSetupClientLoginFailureMessage verifies that when login fails after the
// provider ignored an HCP Terraform workload identity token, the error says
// why the token was ignored instead of pointing at console_api.
func TestSetupClientLoginFailureMessage(t *testing.T) {
	const ignored = `ignoring TFC_WORKLOAD_IDENTITY_TOKEN: its audience [aws.workload.identity] does not include "https://issuer.enforce.dev"; set TFC_WORKLOAD_IDENTITY_AUDIENCE to "https://issuer.enforce.dev"`

	tests := map[string]struct {
		ignoredHCPToken string
		wantContains    string
		wantMissing     string
	}{
		"ignored HCP Terraform token is reported": {
			ignoredHCPToken: ignored,
			wantContains:    ignored,
			wantMissing:     "chainguard.console_api",
		},
		"no ignored token keeps the console_api hint": {
			wantContains: "chainguard.console_api",
			wantMissing:  "HCP Terraform",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// An empty token cache and disabled login make token.Get fail
			// without opening a browser or reaching the network.
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			pd := &providerData{
				consoleAPI: "https://console-api.enforce.dev",
				loginConfig: token.LoginConfig{
					Audience:        "https://console-api.enforce.dev",
					Disabled:        true,
					IgnoredHCPToken: tc.ignoredHCPToken,
				},
			}

			err := pd.setupClient(t.Context())
			if err == nil {
				t.Fatal("setupClient succeeded; want a login failure")
			}
			if !strings.Contains(err.Error(), tc.wantContains) {
				t.Errorf("error %q does not contain %q", err, tc.wantContains)
			}
			if strings.Contains(err.Error(), tc.wantMissing) {
				t.Errorf("error %q contains %q", err, tc.wantMissing)
			}
		})
	}
}

// fakeClients satisfies platform.Clients for testing.
type fakeClients struct {
	platform.Clients
}

func (f *fakeClients) Close() error { return nil }
