package web

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/sameoldchat/sameoldchat/internal/appmanifest"
	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"
)

func (h Handler) developerInstall(w http.ResponseWriter, r *http.Request) {
	principal, csrf, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodPost {
		fields, ok := h.decodeMutation(w, r, "The installation request could not be read.")
		if !ok {
			return
		}
		appID := domain.AppID(fields["app_id"])
		if fields["decision"] == "deny" {
			http.Redirect(w, r, "/app/developer/apps?app="+url.QueryEscape(string(appID)), http.StatusSeeOther)
			return
		}
		version, err := strconv.ParseInt(fields["manifest_version"], 10, 64)
		if fields["decision"] != "approve" || err != nil || version < 1 {
			h.writeOAuthAuthorizationError(w, domain.ErrInvalidOAuth)
			return
		}
		token, err := h.Messages.InstallDeveloperApp(r.Context(), principal.WorkspaceID, principal.UserID, appID, version, domain.ConversationID(fields["incoming_webhook_channel"]))
		if errors.Is(err, domain.ErrInvalidOAuth) {
			h.writePageError(w, http.StatusBadRequest, "Review the installation again", "Check the latest manifest and choose a channel you belong to before allowing access.")
			return
		}
		if err != nil {
			h.writeOAuthAuthorizationError(w, err)
			return
		}
		h.writeHTML(w, developerInstallTemplate, installResult(token, h.responseBaseURL(r)), http.StatusCreated, "The installation credentials could not be displayed.")
		return
	}
	app, manifest, err := h.Messages.GetDeveloperApp(r.Context(), principal.WorkspaceID, principal.UserID, domain.AppID(r.URL.Query().Get("app")))
	if err != nil {
		h.writeOAuthAuthorizationError(w, err)
		return
	}
	parsed, problems := appmanifest.Parse(manifest)
	if len(problems) != 0 || len(parsed.BotScopes)+len(parsed.UserScopes) == 0 {
		h.writePageError(w, http.StatusBadRequest, "Add permissions first", "Save at least one bot or user token scope in OAuth & Permissions.")
		return
	}
	value := domain.OAuthAuthorization{
		AppID: app.ID, AppName: app.Name, ClientID: app.ClientID, WorkspaceID: principal.WorkspaceID,
		UserID: principal.UserID, BotScopes: parsed.BotScopes, UserScopes: parsed.UserScopes,
	}
	h.renderOAuthConsent(w, r, principal, csrf, value, app.ManifestVersion, "")
}

func (h Handler) renderOAuthConsent(w http.ResponseWriter, r *http.Request, principal auth.Principal, csrf string, value domain.OAuthAuthorization, version int64, responseMode string) {
	data := oauthConsentData{
		Action: r.URL.Path, AppName: value.AppName, AppID: value.AppID, ManifestVersion: version,
		BotScopes: scopeConsentViews(value.BotScopes), UserScopes: scopeConsentViews(value.UserScopes),
		CSRFToken: csrf, ClientID: value.ClientID, RedirectURI: value.RedirectURI, State: value.State,
		CodeChallenge: value.CodeChallenge, CodeChallengeMethod: value.CodeChallengeMethod,
		Nonce: value.Nonce, ResponseMode: responseMode,
	}
	if value.WantsIncomingWebhook() {
		channels, err := h.installerWebhookChannels(r.Context(), principal)
		if err != nil {
			h.writePageError(w, http.StatusServiceUnavailable, "Channels are unavailable", "Try again before granting webhook access.")
			return
		}
		data.WebhookChannels = channels
		data.NoWebhookChannels = len(channels) == 0
	}
	h.writeHTML(w, oauthConsentTemplate, data, http.StatusOK, "authorization consent is temporarily unavailable")
}

type developerInstallResult struct {
	AppID                                                    domain.AppID
	BaseURL                                                  string
	Token                                                    domain.OAuthToken
	BotToken, BotRefresh, UserToken, UserRefresh, WebhookURL string
}

func installResult(token domain.OAuthToken, base string) developerInstallResult {
	data := developerInstallResult{AppID: token.AppID, BaseURL: strings.TrimRight(base, "/"), Token: token}
	if token.TokenType.IsBot() {
		data.BotToken, data.BotRefresh = token.AccessToken, token.RefreshToken
		data.UserToken, data.UserRefresh = token.AuthedUserAccessToken, token.AuthedUserRefreshToken
	} else {
		data.UserToken, data.UserRefresh = token.AccessToken, token.RefreshToken
	}
	if token.IncomingWebhookPath != "" {
		data.WebhookURL = data.BaseURL + token.IncomingWebhookPath
	}
	return data
}

var developerInstallTemplate = mustPage(`{{define "title"}}App installed · SameOldChat{{end}}
{{define "styles"}}<style>
.install-result{max-width:680px;margin:calc(6vh / var(--zoom, 1)) auto;padding:24px;overflow-wrap:anywhere}
.install-result h1{font-size:26px;margin:0 0 8px}.install-result p{line-height:1.55}
.install-result dl{margin:24px 0}.install-result dt{font-weight:700;margin:16px 0 6px}
.install-result dd{background:var(--panel);border:1px solid var(--line);border-radius:5px;margin:0;padding:12px}
.install-result pre{white-space:pre-wrap;overflow-wrap:anywhere}.install-result code{user-select:all;white-space:pre-wrap;overflow-wrap:anywhere}
.install-result a{display:inline-block;background:var(--ok);color:var(--on-strong);font-weight:700;text-decoration:none;padding:10px 16px;border-radius:5px}
</style>{{end}}
{{define "content"}}<main class="install-result" data-one-time-secret data-return="/app/developer/apps?app={{.AppID}}">
<h1>App installed in {{.Token.WorkspaceName}}</h1>
<p>Save these credentials now. They’re shown once. Keep them out of source control and logs.</p>
<dl>
{{if .BotToken}}<dt>Bot User OAuth Token</dt><dd><code>{{.BotToken}}</code></dd>{{end}}
{{if .BotRefresh}}<dt>Bot refresh token</dt><dd><code>{{.BotRefresh}}</code></dd>{{end}}
{{if .UserToken}}<dt>User OAuth Token</dt><dd><code>{{.UserToken}}</code></dd>{{end}}
{{if .UserRefresh}}<dt>User refresh token</dt><dd><code>{{.UserRefresh}}</code></dd>{{end}}
{{if .Token.RefreshToken}}<dt>Access expires</dt><dd>{{.Token.ExpiresAt.Format "Jan 2, 2006 15:04 UTC"}}</dd>{{end}}
{{if .WebhookURL}}<dt>Webhook URL for #{{.Token.IncomingWebhookChannelName}}</dt><dd><code>{{.WebhookURL}}</code></dd>
{{else if .Token.IncomingWebhookChannel}}<dt role="alert">Webhook unavailable</dt><dd>Check your channel membership, then reinstall to request a new webhook.</dd>{{end}}
<dt>Web API base URL</dt><dd><code>{{.BaseURL}}/api/</code></dd>
</dl>
{{if .WebhookURL}}<p>Set <code>SLACK_WEBHOOK_URL</code> to the webhook URL and send a test message.</p>
<pre><code>curl -H 'Content-Type: application/json' \
  -d '{"text":"Hello from my app"}' \
  "$SLACK_WEBHOOK_URL"</code></pre>{{end}}
<p><a href="/app/developer/apps?app={{.AppID}}">Back to app settings</a></p>
</main>{{end}}
{{define "scripts"}}` + developerAppsScript + `{{end}}`)

func (h Handler) uninstallDeveloperApp(w http.ResponseWriter, r *http.Request) {
	principal, _, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	fields, ok := h.decodeMutation(w, r, "The app was not uninstalled.")
	if !ok {
		return
	}
	id := domain.AppID(fields["app_id"])
	if err := h.Messages.UninstallDeveloperApp(r.Context(), principal.WorkspaceID, principal.UserID, id); err != nil {
		h.writePageError(w, developerAppStatus(err), "Could not uninstall the app", developerAppError(err))
		return
	}
	http.Redirect(w, r, "/app/developer/apps?app="+url.QueryEscape(string(id)), http.StatusSeeOther)
}

func (h Handler) disableDeveloperWebhook(w http.ResponseWriter, r *http.Request) {
	principal, _, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	fields, ok := h.decodeMutation(w, r, "The webhook was not disabled.")
	if !ok {
		return
	}
	id := domain.AppID(fields["app_id"])
	if err := h.Messages.DisableDeveloperWebhook(r.Context(), principal.WorkspaceID, principal.UserID, id, domain.IncomingWebhookID(fields["webhook_id"])); err != nil {
		h.writePageError(w, developerAppStatus(err), "Could not disable the webhook", developerAppError(err))
		return
	}
	http.Redirect(w, r, "/app/developer/apps?app="+url.QueryEscape(string(id))+"#bindings", http.StatusSeeOther)
}
