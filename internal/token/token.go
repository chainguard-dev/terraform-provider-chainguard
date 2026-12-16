/*
Copyright 2023 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package token

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/sigstore/cosign/v2/pkg/providers"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"chainguard.dev/sdk/auth"
	"chainguard.dev/sdk/auth/login"
	sdktoken "chainguard.dev/sdk/auth/token"
	"chainguard.dev/sdk/sts"
	"chainguard.dev/sdk/uidp"
)

const (
	// auth0ClientID is the oauth2 clientID to indicate to the issuer to
	// authenticate with Auth0.
	auth0ClientID = "auth0"

	// tokenLifeBuffer is the amount of remaining life required to use
	// a token before attempting to generate a new one.
	tokenLifeBuffer = time.Minute
)

var lock sync.RWMutex

// withAlias returns a normalized alias to use for storing/retrieving the local Chainguard
// token based on an attribute of the configuration. We use the identity ID as the alias to
// allow callers to use multiple provider blocks within the same environment, given they use
// a different identity ID. Unfortunately, we don't have programmatic access to the `alias`
// field in the provider block, so identity ID is used as a stand in.
// NB: WithAlias("") is a no-op, so this is backwards compatible with current implementations that
// do not set the identity ID.
func withAlias(cfg LoginConfig) sdktoken.Option {
	// Since the alias will become part of a path, normalize it to use
	// _ rather than / for delimiters.
	a := strings.ReplaceAll(cfg.IdentityID, "/", "_")
	return sdktoken.WithAlias(a)
}

// Get retrieves a Chainguard token, refreshing it if expired/non-existent or forceRefresh == true.
// If automatic authentication is disabled, returns an unauthenticated error.
func Get(ctx context.Context, cfg LoginConfig, forceRefresh bool) ([]byte, error) {
	// Get the remaining life of the current token.
	lock.RLock()
	life := sdktoken.RemainingLife(sdktoken.KindAccess, cfg.Audience, tokenLifeBuffer, withAlias(cfg))
	lock.RUnlock()

	// If token is expired or not found, or we're forcing a refresh, login and save a new one.
	if life <= 0 || forceRefresh {
		if err := refreshChainguardToken(ctx, cfg, forceRefresh); err != nil {
			return nil, err
		}
	}

	lock.RLock()
	defer lock.RUnlock()
	return sdktoken.Load(sdktoken.KindAccess, cfg.Audience, withAlias(cfg))
}

// refreshChainguardToken attempts to get a new Chainguard token either through user browser flow,
// or by exchanging a given OIDC token, unless auto-login is disabled.
func refreshChainguardToken(ctx context.Context, cfg LoginConfig, forceRefresh bool) error {
	// Bail if auto-login is disabled.
	if cfg.Disabled {
		tflog.Info(ctx, "automatic authentication disabled")
		return status.Error(codes.Unauthenticated, "automatic auth disabled")
	}

	// Obtain a write lock since we may be updating the token.
	lock.Lock()
	defer lock.Unlock()

	// Re-check under write lock: if another goroutine already refreshed the token
	// and it's now valid, skip the refresh. Always refresh if explicitly forced.
	if !forceRefresh && sdktoken.RemainingLife(sdktoken.KindAccess, cfg.Audience, tokenLifeBuffer, withAlias(cfg)) > 0 {
		return nil
	}

	tflog.Info(ctx, "refreshing Chainguard token", map[string]any{
		"UseRefreshTokens": cfg.UseRefreshTokens,
	})
	var (
		accessToken, refreshToken string
		err                       error
	)

	// If configured to use refresh tokens, attempt to exchange it for a new access token.
	if cfg.UseRefreshTokens {
		if cfg.IdentityID == "" {
			accessToken, err = refreshFromFamily(ctx, cfg)
		} else {
			accessToken, refreshToken, err = exchangeRefreshToken(ctx, cfg)
			if err == nil && refreshToken == "" {
				err = errors.New("refresh exchange returned no refresh token")
			}
		}
		if err == nil && accessToken != "" {
			return saveTokens(accessToken, refreshToken, cfg)
		}
		// If refresh token exchange failed, fall through to login flow
		tflog.Warn(ctx, fmt.Sprintf("failed to exchange refresh token: %v", err))
	}

	if cfg.IdentityToken != "" {
		accessToken, err = exchangeAmbient(ctx, cfg)
	} else {
		accessToken, refreshToken, err = getChainguardToken(ctx, cfg)
	}
	if err != nil {
		return fmt.Errorf("failed to get Chainguard token: %w", err)
	}

	return saveTokens(accessToken, refreshToken, cfg)
}

func saveTokens(accessToken, refreshToken string, cfg LoginConfig) error {
	if err := sdktoken.Save([]byte(accessToken), sdktoken.KindAccess, cfg.Audience, withAlias(cfg)); err != nil {
		return fmt.Errorf("failed to save Chainguard token: %w", err)
	}
	if refreshToken != "" {
		if err := sdktoken.Save([]byte(refreshToken), sdktoken.KindRefresh, cfg.Audience, withAlias(cfg)); err != nil {
			return fmt.Errorf("failed to save refresh token: %w", err)
		}
	}
	return nil
}

// getChainguardToken gets a Chainguard token by launching a browser and having the user authenticate
// through the configured OIDC identity provider.
func getChainguardToken(ctx context.Context, cfg LoginConfig) (accessToken string, refreshToken string, err error) {
	tflog.Info(ctx, "launching browser login flow")
	loginCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	opts := []login.Option{
		login.WithIssuer(cfg.Issuer),
		login.WithAudience([]string{cfg.Audience}),
		login.WithIdentity(cfg.IdentityID),
	}
	if cfg.UseRefreshTokens {
		opts = append(opts, login.WithCreateRefreshToken())
	}
	// Decide which external IDP we're using. These are mutually exclusive options.
	// If both are set, prefer identity provider UIDP over org name.
	switch {
	case cfg.IdentityProvider != "":
		opts = append(opts, login.WithIdentityProvider(cfg.IdentityProvider))
	case cfg.OrgName != "":
		opts = append(opts, login.WithOrgName(cfg.OrgName))
	default:
		// NB: It is safe to set the auth0 connection even if the config is an empty string,
		// since it will only be added to the issuer URL parameters if it is non-empty.
		opts = append(opts, login.WithClientID(auth0ClientID), login.WithAuth0Connection(cfg.Auth0Connection))
	}

	return login.Login(loginCtx, opts...)
}

// stsRefresh presents refreshToken to the issuer and returns the access token
// and the refresh token the issuer answered with. A package var so tests can
// substitute it without a live issuer; tests that swap it must not run in
// parallel.
var stsRefresh = func(ctx context.Context, cfg LoginConfig, refreshToken string) (accessToken, successor string, err error) {
	return sts.New(cfg.Issuer, cfg.Audience, sts.WithUserAgent(cfg.UserAgent)).Refresh(ctx, refreshToken)
}

// refreshFromFamily exchanges the refresh token that covers cfg.Audience in the
// SDK's refresh-token family store, which chainctl shares, and returns the new
// access token. The SDK stores the successor refresh token itself.
//
// The exchange runs under the store's cross-process lock. Without it, the
// provider and chainctl could both present the same token of a rotating
// family, and the issuer treats the second presentation as replay and revokes
// the family. chainctl writes no per-audience copy of a rotating family, so
// the family store is the only place its refresh token can be read from.
func refreshFromFamily(ctx context.Context, cfg LoginConfig) (string, error) {
	tflog.Info(ctx, "exchanging refresh token for access token")
	var accessToken string
	err := sdktoken.Refresh(ctx, cfg.Audience, func(ctx context.Context, presented string) (string, error) {
		access, successor, err := stsRefresh(ctx, cfg, presented)
		if err != nil {
			return "", sts.AsSupersededRefreshToken(err)
		}
		accessToken = access
		return successor, nil
	}, sdktoken.WithIssuer(cfg.Issuer))
	if errors.Is(err, sdktoken.ErrSuccessorNotStored) {
		// The access token is valid, and failing would not bring back the
		// refresh token the exchange superseded.
		tflog.Warn(ctx, fmt.Sprintf("%v; the next refresh needs a new login", err))
		return accessToken, nil
	}
	if err != nil {
		return "", fmt.Errorf("refreshing from the token family: %w", err)
	}
	return accessToken, nil
}

// exchangeRefreshToken exchanges the provider's own refresh token stored under
// the identity alias. The family store does not support aliases, and chainctl
// never writes under one, so a pinned identity keeps its own token here.
func exchangeRefreshToken(ctx context.Context, cfg LoginConfig) (cgToken string, refreshToken string, err error) {
	tflog.Info(ctx, "exchanging refresh token for access token")
	refreshTokenBytes, err := sdktoken.Load(sdktoken.KindRefresh, cfg.Audience, withAlias(cfg))
	if err != nil {
		return "", "", fmt.Errorf("failed to load refresh token: %w", err)
	}
	return stsRefresh(ctx, cfg, string(refreshTokenBytes))
}

// ResolveIdentityToken applies the OIDC identity token source precedence:
// TF_CHAINGUARD_IDENTITY_TOKEN env > ambient credentials > fallback > HCP
// Terraform workload identity token. The ambient branch mints a fresh token on
// every call, so reusing this at refresh time re-mints rather than reusing a
// possibly-expired token. It is the single source of precedence shared by
// provider Configure and refresh.
//
// ignoredHCPToken says why an HCP Terraform workload identity token was
// ignored. It is empty unless no other source supplied a token and the
// provider ignored every HCP Terraform token it found.
func ResolveIdentityToken(ctx context.Context, issuer, fallback string) (token, ignoredHCPToken string, err error) {
	switch {
	case os.Getenv("TF_CHAINGUARD_IDENTITY_TOKEN") != "":
		return os.Getenv("TF_CHAINGUARD_IDENTITY_TOKEN"), "", nil
	case providers.Enabled(ctx):
		tok, err := providers.Provide(ctx, issuer)
		return tok, "", err
	case fallback != "":
		return fallback, "", nil
	default:
		tok, ignored := hcpTerraformIdentityToken(ctx, issuer)
		return tok, ignored, nil
	}
}

// hcpTerraformIdentityToken returns the workload identity token that HCP
// Terraform injects into each plan and apply, or "" outside HCP Terraform.
// HCP Terraform exposes the token only as an environment variable, which a
// Terraform configuration cannot read, so the provider reads it directly.
//
// A workspace that sets TFC_WORKLOAD_IDENTITY_AUDIENCE gets
// TFC_WORKLOAD_IDENTITY_TOKEN. A workspace that sets the tagged
// TFC_WORKLOAD_IDENTITY_AUDIENCE_CHAINGUARD gets a separate
// TFC_WORKLOAD_IDENTITY_TOKEN_CHAINGUARD, which leaves the untagged token free
// for other tools. The tagged token wins when both are present.
//
// Either token is used only when its audience includes the issuer the
// provider will exchange it with. The untagged token may have been minted for
// another tool, and the issuer comes from console_api, which the configuration
// can change. Without the check, the provider could send a credential to a
// service it wasn't minted for. A tagged token that fails the check falls
// through to the untagged one.
//
// When it returns no token, ignored says why it ignored each token it found,
// one per line, or is empty if it found none.
func hcpTerraformIdentityToken(ctx context.Context, issuer string) (token, ignored string) {
	tagged, taggedIgnored := hcpTokenForIssuer(ctx, issuer, "TFC_WORKLOAD_IDENTITY_TOKEN_CHAINGUARD", "TFC_WORKLOAD_IDENTITY_AUDIENCE_CHAINGUARD")
	if tagged != "" {
		return tagged, ""
	}
	untagged, untaggedIgnored := hcpTokenForIssuer(ctx, issuer, "TFC_WORKLOAD_IDENTITY_TOKEN", "TFC_WORKLOAD_IDENTITY_AUDIENCE")
	if untagged != "" {
		return untagged, ""
	}
	// Either reason may be empty; TrimSpace drops the separator then.
	return "", strings.TrimSpace(taggedIgnored + "\n" + untaggedIgnored)
}

// hcpTokenForIssuer returns the token in tokenVar if its audience includes
// issuer. Otherwise it logs a warning naming audienceVar, the workspace
// variable that sets the token's audience, and returns that warning as
// ignored.
func hcpTokenForIssuer(ctx context.Context, issuer, tokenVar, audienceVar string) (token, ignored string) {
	tok := os.Getenv(tokenVar)
	if tok == "" {
		return "", ""
	}
	audiences, err := auth.ExtractAudiences(tok)
	if err != nil || !slices.Contains(audiences, issuer) {
		ignored = fmt.Sprintf("ignoring %s: its audience %v does not include %q; set %s to %q",
			tokenVar, audiences, issuer, audienceVar, issuer)
		tflog.Warn(ctx, ignored)
		return "", ignored
	}
	return tok, ""
}

// identityTokenForExchange resolves the OIDC token to exchange on refresh, falling
// back to the configured token (the captured one) if re-minting fails.
func identityTokenForExchange(ctx context.Context, cfg LoginConfig) string {
	tok, _, err := ResolveIdentityToken(ctx, cfg.Issuer, cfg.IdentityToken)
	if err != nil {
		tflog.Warn(ctx, fmt.Sprintf("failed to re-mint ambient identity token, reusing configured token: %v", err))
		return cfg.IdentityToken
	}
	return tok
}

// stsExchange runs the STS exchange targeting identityID ("" means untargeted).
// A package var so tests can substitute it without a live issuer; tests that
// swap it must not run in parallel (it is process-global mutable state).
var stsExchange = func(ctx context.Context, cfg LoginConfig, idToken, identityID string) (string, error) {
	opts := []sts.ExchangerOption{
		sts.WithUserAgent(cfg.UserAgent),
		sts.WithIdentity(identityID),
	}
	tok, err := sts.ExchangePair(ctx, cfg.Issuer, cfg.Audience, idToken, opts...)
	if err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

// exchangeToken exchanges the given OIDC token (or path to one) for a Chainguard
// token, targeting identityID ("" means an untargeted exchange).
func exchangeToken(ctx context.Context, idToken string, cfg LoginConfig, identityID string) (string, error) {
	tflog.Info(ctx, "exchanging oidc token for chainguard token")

	// If idToken is a path rather than a token, read the token from that file.
	if _, err := os.Stat(idToken); err == nil {
		b, err := os.ReadFile(idToken)
		if err != nil {
			return "", err
		}
		idToken = string(b)
	}

	return stsExchange(ctx, cfg, idToken, identityID)
}

// effectiveExchangeIdentity returns the identity to target on refresh: the pin if
// set, else the current token's sub (the identity it was minted for), else "".
func effectiveExchangeIdentity(ctx context.Context, cfg LoginConfig) string {
	if cfg.IdentityID != "" {
		return cfg.IdentityID
	}
	raw, err := sdktoken.Load(sdktoken.KindAccess, cfg.Audience, withAlias(cfg))
	if err != nil {
		// No current token to inherit an identity from; stay untargeted.
		return ""
	}
	_, sub, err := auth.ExtractIssuerAndSubject(string(raw))
	if err != nil {
		tflog.Warn(ctx, fmt.Sprintf("cannot read identity from current token; using untargeted exchange: %v", err))
		return ""
	}
	// Only target a well-formed UIDP; reuse the same check the schema validator applies to a pinned identity_id.
	if !uidp.Valid(sub) {
		tflog.Warn(ctx, fmt.Sprintf("current token sub %q is not a valid UIDP; using untargeted exchange", sub))
		return ""
	}
	return sub
}

// exchangeAmbient exchanges the OIDC token targeting the session's current identity.
// If that identity was derived (not pinned) and the exchange fails, it retries untargeted.
func exchangeAmbient(ctx context.Context, cfg LoginConfig) (string, error) {
	idToken := identityTokenForExchange(ctx, cfg)
	target := effectiveExchangeIdentity(ctx, cfg)
	tok, err := exchangeToken(ctx, idToken, cfg, target)
	if err != nil && target != "" && cfg.IdentityID == "" {
		tflog.Warn(ctx, fmt.Sprintf("targeted exchange for derived identity failed; retrying untargeted: %v", err))
		return exchangeToken(ctx, idToken, cfg, "")
	}
	return tok, err
}
