package store

import (
	"strings"
	"time"

	"github.com/sameoldchat/sameoldchat/internal/domain"
)

// OAuthRedirectMatches is the redirect_uri rule for redeeming a code, shared by
// every repository. Slack's contract is "must match the originally submitted
// URI (if one was sent)": a redirect_uri named at authorization must be named
// again, identically, while an authorization that relied on the app's single
// configured redirect leaves the exchange free to omit it. The grant records
// the URI as the installer's request named it, or empty.
func OAuthRedirectMatches(authorized, presented string) bool {
	return authorized == "" || authorized == presented
}

// OAuthGrantIssue decides which credential a code redemption issues. The v2
// exchange asks for a bot token, but a grant that carries no bot scopes — a
// user-scope-only install — has no bot to issue for: Slack answers it with the
// installer's user token under authed_user and nothing at the top level. The
// installer's token, minted alongside the bot token for exactly this seat,
// then becomes the issued credential, and its refresh token and expiry come
// with it.
func OAuthGrantIssue(grant domain.OAuthCode, requested domain.TokenType, accessToken string, token domain.OAuthToken) (domain.TokenType, string, domain.OAuthToken, error) {
	// A user-only exchange may never turn the bot's permissions into an
	// installer token via the combined legacy Scopes fallback.
	if requested == domain.TokenUser && len(grant.UserScopes) == 0 && len(grant.BotScopes) > 0 {
		return "", "", domain.OAuthToken{}, ErrNotFound
	}
	if requested != domain.TokenBot || len(domain.NormalizeScopes(grant.BotScopes)) != 0 || grant.BotID != "" {
		return requested, accessToken, token, nil
	}
	if strings.TrimSpace(token.AuthedUserAccessToken) == "" {
		return "", "", domain.OAuthToken{}, InvalidArgument("missing installer user access token")
	}
	accessToken = token.AuthedUserAccessToken
	token.TokenType = domain.TokenUser
	token.RefreshToken = token.AuthedUserRefreshToken
	token.ExpiresAt = token.AuthedUserExpiresAt
	token.AuthedUserAccessToken = ""
	token.AuthedUserRefreshToken = ""
	token.AuthedUserExpiresAt = time.Time{}
	return domain.TokenUser, accessToken, token, nil
}

// AddOAuthScopes carries live and refreshable v2 grants forward on reinstall. The caller reads
// this app's authorizations in the installing workspace within the redemption
// transaction. Never introduce a token class that was not requested, cross
// installer identities or revive a revoked credential.
func AddOAuthScopes(grant domain.OAuthCode, existing []domain.AppAuthorization) domain.OAuthCode {
	for _, value := range existing {
		if value.WorkspaceID != grant.WorkspaceID {
			continue
		}
		switch {
		case value.TokenType == domain.TokenBot && len(grant.BotScopes) > 0 && value.BotID == grant.BotID && value.UserID == grant.BotUserID:
			grant.BotScopes = domain.NormalizeScopes(append(grant.BotScopes, value.Scopes...))
		case value.TokenType == domain.TokenUser && len(grant.UserScopes) > 0 && value.UserID == grant.UserID:
			grant.UserScopes = domain.NormalizeScopes(append(grant.UserScopes, value.Scopes...))
		}
	}
	return grant
}
