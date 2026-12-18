package web

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/sameoldchat/sameoldchat/internal/appmanifest"
	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/domain"

	"github.com/sameoldchat/sameoldchat/internal/store"
)

const starterAppManifest = `{
  "display_information": {
    "name": "My app",
    "description": "A SameOldChat app"
  },
  "oauth_config": {
    "scopes": {
      "bot": ["chat:write"]
    }
  },
  "features": {
    "app_home": {
      "home_tab_enabled": true,
      "messages_tab_enabled": true
    }
  },
  "settings": {
    "token_rotation_enabled": false,
    "socket_mode_enabled": false
  }
}`

// A one-time credential is rendered in the POST response because its plaintext
// cannot be recovered for a later GET. replaceState alone changed the visible
// URL but WebKit retained the POST method for reload. Replacing the POST entry
// and then pushing a same-document GET-shaped entry makes refresh fetch the
// safe app page. If Back reaches the replaced entry, immediately navigating to
// that safe GET prevents the cached secret document from resurfacing.
const developerAppsScript = `<script>(function(){var secret=document.querySelector('[data-one-time-secret][data-return]');if(!secret||!window.history||typeof window.history.replaceState!=='function'||typeof window.history.pushState!=='function')return;var target=secret.getAttribute('data-return');if(typeof target!=='string'||target.charAt(0)!=='/'||target.charAt(1)==='/')return;window.history.replaceState({oneTimeSecret:false},'',target);window.history.pushState({oneTimeSecret:true},'',target);window.addEventListener('popstate',function(){window.location.replace(target)},{once:true})})();</script>`

type developerAppsData struct {
	IsOwner       bool
	AccessError   bool
	Collaborators []domain.User
	Candidates    []domain.User
	Manager       domain.AppID
	Webhooks      []domain.DeveloperWebhook
	WebhookError  bool
	// Shell is the workspace frame the page renders inside.
	Shell                          shellView
	Apps                           []domain.App
	Selected                       *domain.App
	Manifest                       string
	CSRFToken                      string
	Error                          string
	Notice                         string
	Problems                       []appmanifest.Error
	Credentials                    *domain.AppCredentials
	Configuration                  *domain.AppConfigurationCredentials
	AppToken                       *domain.AppTokenCredentials
	AppTokens                      []appTokenView
	Pickers                        []appScopePicker
	BaseURL                        string
	Installed, CanInstall, Unsaved bool
	BotGrants, UserGrants          string
	GrantError, TokenError         bool
	InstallURL                     string
	DatastoreURL                   string
	DeliveryURL                    string
}

// appTokenView is one issued app-level token in the inventory. It is named by a
// short prefix of the stored hash — never the token, which is shown once at
// issuance and never again — with its issue time and whether it is still live.
type appTokenView struct {
	ID       string
	ShortID  string
	IssuedAt string
	Scopes   string
	Revoked  bool
}

func developerAppTokenViews(summaries []domain.AppTokenSummary) []appTokenView {
	views := make([]appTokenView, 0, len(summaries))
	for _, summary := range summaries {
		short := summary.ID
		if len(short) > 12 {
			short = short[:12]
		}
		issued := "Issue time not recorded"
		if !summary.IssuedAt.IsZero() {
			issued = summary.IssuedAt.UTC().Format("Jan 2, 2006 15:04 UTC")
		}
		views = append(views, appTokenView{
			ID: summary.ID, ShortID: short, IssuedAt: issued,
			Scopes: strings.Join(summary.Scopes, ", "), Revoked: summary.Revoked,
		})
	}
	return views
}

func (h Handler) loadDeveloperSettings(r *http.Request, principal auth.Principal, data *developerAppsData) {
	data.Pickers = appScopePickers()
	data.BaseURL = strings.TrimRight(h.responseBaseURL(r), "/")
	if data.Selected == nil {
		return
	}
	appID := data.Selected.ID
	data.IsOwner = data.Selected.OwnerID == principal.UserID
	data.AccessError = h.loadCollaborators(r, principal, data) != nil
	summaries, err := h.Messages.ListDeveloperAppTokens(r.Context(), principal.WorkspaceID, principal.UserID, appID)
	data.TokenError = err != nil
	data.AppTokens = developerAppTokenViews(summaries)
	grants, err := h.Messages.ListAppAuthorizations(r.Context(), appID, principal.WorkspaceID)
	installations, installErr := h.Messages.ListAppInstallations(r.Context(), appID)
	data.GrantError = err != nil || installErr != nil
	for _, installation := range installations {
		if installation.WorkspaceID == principal.WorkspaceID && installation.Enabled {
			data.Installed = true
			break
		}
	}
	hooks, hookErr := h.Messages.ListDeveloperWebhooks(r.Context(), principal.WorkspaceID, principal.UserID, appID)
	data.WebhookError = hookErr != nil
	data.Webhooks = hooks
	for _, grant := range grants {
		if grant.TokenType.IsBot() {
			data.BotGrants = strings.Join(grant.Scopes, ", ")
		} else if grant.UserID == principal.UserID {
			data.UserGrants = strings.Join(grant.Scopes, ", ")
		}
	}
}

const developerAppsMarkup = `{{define "title"}}Developer apps · SameOldChat{{end}}
{{define "styles"}}` + shellStyle + shellPageStyle + `<style>


.layout{max-width:1180px;margin:0 auto;padding:28px 22px}.heading{border-bottom:1px solid var(--line);padding-bottom:18px;margin-bottom:22px}
.heading h1{margin:0 0 4px;font-size:26px}.muted{color:var(--muted)}
.grid{display:grid;grid-template-columns:minmax(220px,300px) minmax(0,1fr);gap:22px;align-items:start}
.card{background:var(--panel);border:1px solid var(--line);border-radius:10px;padding:20px}.card h2{margin-top:0}
.app-list{display:grid;gap:8px;margin:0 0 18px;padding:0;list-style:none}.app-link{display:block;border:1px solid var(--line);border-radius:7px;padding:10px 12px;text-decoration:none;color:var(--text);background:var(--bg)}
.app-link[aria-current=page]{border-color:var(--action);box-shadow:inset 3px 0 var(--action)}.app-link strong,.app-link small{display:block}.app-link small{color:var(--muted);margin-top:2px}
.field{display:grid;gap:6px;margin:12px 0}.field textarea{width:100%;min-height:430px;resize:vertical;border:1px solid var(--field-line);border-radius:6px;background:var(--bg);color:var(--text);padding:12px;font:13px/1.5 ui-monospace,SFMono-Regular,Consolas,monospace;tab-size:2}
.actions{display:flex;flex-wrap:wrap;gap:9px;align-items:center}.button{border:0;border-radius:5px;background:var(--ok);color:var(--on-strong);padding:9px 14px;font-weight:700}.button.secondary{background:var(--bg);color:var(--text);border:1px solid var(--field-line)}.button.danger{background:var(--danger);color:var(--on-strong)}
.secret{margin:0 0 18px;padding:16px;border:2px solid var(--ok);border-radius:8px;background:var(--bg)}.secret h2{margin:0 0 4px}.secret dl{display:grid;grid-template-columns:max-content minmax(0,1fr);gap:7px 14px}.secret dt{font-weight:700}.secret dd{margin:0;min-width:0}.secret code{overflow-wrap:anywhere;user-select:all}
.problems{margin:0 0 14px;padding:12px 16px 12px 34px;border:1px solid var(--danger);border-radius:7px;background:var(--danger-bg);color:var(--danger)}
.meta{display:flex;flex-wrap:wrap;gap:8px;margin:0 0 12px}.pill{border:1px solid var(--line);border-radius:99px;padding:3px 8px;font-size:12px;color:var(--muted)}
.collaborator-list{list-style:none;padding:0}.collaborator-list li{gap:12px;padding:8px 0;flex-wrap:wrap;overflow-wrap:anywhere}.collaborator-list form{margin:0}.inline{display:inline}.empty{color:var(--muted)}
.app-tokens{margin-top:16px}.app-tokens h3{margin:0 0 8px}.app-token-table{width:100%;border-collapse:collapse;font-size:13px}.app-token-table th,.app-token-table td{text-align:left;padding:7px 10px;border-bottom:1px solid var(--line);vertical-align:middle}.app-token-table th{color:var(--muted);font-weight:700}.app-token-table code{overflow-wrap:anywhere}.app-token-table tr.token-revoked td{color:var(--muted)}.app-token-table .button{padding:5px 10px}
@media(max-width:760px){.grid{grid-template-columns:minmax(0,1fr)}.layout{padding:20px 14px}.field textarea{min-height:320px}.secret dl{grid-template-columns:1fr}.app-token-table{display:block;overflow-x:auto}}
` + appEditorStyle + `</style>{{end}}
{{define "content"}}
{{template "shell-open" .Shell}}
<main class="layout">
  <div class="heading"><h1>Developer apps</h1><p class="muted">Configure an app and test it in this workspace. <a href="/app/apps">Open installed apps</a>.</p></div>
  {{if .Error}}<p class="form-error" role="alert">{{.Error}}</p>{{end}}{{if .Notice}}<p class="notice" role="status">{{.Notice}}</p>{{end}}
  {{if .Credentials}}<section class="secret" data-one-time-secret data-return="/app/developer/apps?app={{.Selected.ID}}" aria-labelledby="credentials-heading"><h2 id="credentials-heading">Save these app credentials now</h2><p class="muted">These credentials are shown only once. Keep them out of source control and logs.</p><dl><dt>Client ID</dt><dd><code>{{.Credentials.ClientID}}</code></dd><dt>Client secret</dt><dd><code>{{.Credentials.ClientSecret}}</code></dd><dt>Signing secret</dt><dd><code>{{.Credentials.SigningSecret}}</code></dd><dt>Verification token</dt><dd><code>{{.Credentials.VerificationToken}}</code></dd></dl></section>{{end}}
  {{if .Configuration}}<section class="secret" data-one-time-secret data-return="{{if .Selected}}/app/developer/apps?app={{.Selected.ID}}{{else}}/app/developer/apps{{end}}" aria-labelledby="configuration-heading"><h2 id="configuration-heading">Save this configuration token now</h2><p class="muted">Use it with apps.manifest.*. It expires in 12 hours; the refresh token is one-time-use.</p><dl><dt>Access token</dt><dd><code>{{.Configuration.Token}}</code></dd><dt>Refresh token</dt><dd><code>{{.Configuration.RefreshToken}}</code></dd><dt>Expires</dt><dd><time datetime="{{.Configuration.ExpiresAt.Format "2006-01-02T15:04:05Z07:00"}}">{{.Configuration.ExpiresAt.Format "Jan 2, 2006 15:04 UTC"}}</time></dd></dl></section>{{end}}
  {{if .AppToken}}<section class="secret" data-one-time-secret data-return="/app/developer/apps?app={{.Selected.ID}}" aria-labelledby="app-token-heading"><h2 id="app-token-heading">Save this app-level token now</h2><p class="muted">Use this token only for the app-level permissions listed below. It is shown once.</p><dl><dt>Token</dt><dd><code>{{.AppToken.Token}}</code></dd><dt>Scopes</dt><dd>{{range $index, $scope := .AppToken.Scopes}}{{if $index}}, {{end}}<code>{{$scope}}</code>{{end}}</dd></dl></section>{{end}}
  <div class="grid">
    <aside class="card" aria-labelledby="app-list-heading"><div class="section-row"><h2 id="app-list-heading">Your Apps</h2>{{if .Selected}}<a href="/app/developer/apps">Create an app</a>{{end}}</div><ul class="app-list">{{range .Apps}}<li><a class="app-link" href="/app/developer/apps?app={{.ID}}"{{if and $.Selected (eq $.Selected.ID .ID)}} aria-current="page"{{end}}><strong>{{.Name}}</strong><small>{{.ID}} · manifest v{{.ManifestVersion}}</small></a></li>{{else}}<li class="empty">You have not created an app yet.</li>{{end}}</ul>
      <details class="settings-nav" open><summary>App settings</summary><nav class="app-nav" aria-label="App settings">
        <a href="#basic">Basic Information</a>{{if .Selected}}<a href="#install">Install App</a><a href="#app-tokens">App-Level Tokens</a>{{end}}
        <a href="#permissions">OAuth &amp; Permissions</a><a href="#webhooks">Incoming Webhooks</a>
        <a href="#socket">Socket Mode</a><a href="#events">Event Subscriptions</a><a href="#interactive">Interactivity &amp; Shortcuts</a>
        <a href="#commands">Slash Commands</a><a href="#home">App Home</a><a href="#manifest">App Manifest</a>
        {{if .Selected}}<a href="#collaborators">Collaborators</a>{{if .IsOwner}}<a href="#distribution-heading">Distribution</a>{{end}}<a href="{{.DeliveryURL}}">Delivery health</a>{{end}}
      </nav></details>
      <form method="post" action="/app/developer/apps/configuration-token"><input type="hidden" name="_csrf" value="{{.CSRFToken}}">{{if .Selected}}<input type="hidden" name="app_id" value="{{.Selected.ID}}">{{end}}<button class="button secondary" type="submit">Issue configuration token</button></form>
    </aside>
    <section class="card" aria-labelledby="manifest-heading">
      <div class="section-row"><h2 id="manifest-heading">{{if .Selected}}Edit {{.Selected.Name}}{{else}}Create an app{{end}}</h2></div>
      {{if .Selected}}<div class="meta"><span class="pill">{{.Selected.ID}}</span><span class="pill">Client {{.Selected.ClientID}}</span><span class="pill">Manifest v{{.Selected.ManifestVersion}}</span>{{if .Selected.SocketModeEnabled}}<span class="pill">Socket Mode</span>{{end}}{{if .Selected.TokenRotationEnabled}}<span class="pill">Token rotation</span>{{end}}{{if eq .Selected.Distribution "public"}}<span class="pill">Distributed</span>{{else}}<span class="pill">Private</span>{{end}}</div>{{end}}
      {{if .Selected}}<section class="settings-group" id="install" aria-labelledby="install-title">
        <h3 id="install-title">Install App</h3>
        <p>Point your SDK at <code>{{.BaseURL}}/api/</code>.</p>
        {{if .GrantError}}<p role="alert">Current permissions couldn’t be loaded. Reload to try again.</p>{{else}}
        {{if .BotGrants}}<p>Bot access · <code>{{.BotGrants}}</code></p>{{end}}
        {{if .UserGrants}}<p>Your access · <code>{{.UserGrants}}</code></p>{{end}}{{end}}
        <div class="actions" data-saved-settings{{if .Unsaved}} hidden{{end}}>
          {{if .CanInstall}}<a class="button" href="/app/developer/apps/install?app={{.Selected.ID}}">{{if .Installed}}Reinstall to Workspace{{else}}Install to Workspace{{end}}</a>
          {{else}}<a href="#permissions">Add a bot or user scope to install</a>{{end}}
          {{if .InstallURL}}<a href="{{.InstallURL}}">Open install flow</a>{{end}}
          {{if .DatastoreURL}}<a href="{{.DatastoreURL}}">Manage hosted datastores</a>{{end}}
          {{if .DeliveryURL}}<a href="{{.DeliveryURL}}">View event delivery health</a>{{end}}
        </div><p data-unsaved{{if not .Unsaved}} hidden{{end}}>Save your changes before installing.</p>
        {{if .Installed}}
        <details class="uninstall"><summary>Remove from workspace</summary>
          <p>Uninstalling revokes installation tokens, disables incoming webhooks and removes hosted datastore items in this workspace. The app definition and app-level tokens remain.</p>
          <form method="post" action="/app/developer/apps/uninstall">
            <input type="hidden" name="_csrf" value="{{.CSRFToken}}"><input type="hidden" name="app_id" value="{{.Selected.ID}}">
            <button type="submit" class="button danger">Uninstall app</button>
          </form>
        </details>{{end}}
      </section>
      {{if .WebhookError}}<p role="alert">Webhook inventory unavailable. Reload to try again.</p>{{else if .Webhooks}}
      <section id="bindings" class="settings-group" aria-labelledby="bindings-title"><h3 id="bindings-title">Incoming webhooks in your workspace</h3>
        <p>Only channels you belong to are listed. For a new URL, reinstall and choose a channel.</p>
        {{range .Webhooks}}<div class="section-row">
          <p><strong>#{{.Channel}}</strong> · {{.CreatedAt.Format "Jan 2, 2006 15:04:05 UTC"}}</p>
          {{if .Enabled}}<form method="post" action="/app/developer/apps/webhook/disable">
            <input type="hidden" name="_csrf" value="{{$.CSRFToken}}"><input type="hidden" name="app_id" value="{{$.Selected.ID}}">
            <input type="hidden" name="webhook_id" value="{{.ID}}">
            <button class="button secondary" type="submit" aria-label="Disable webhook for #{{.Channel}} ({{.ID}})">Disable webhook</button>
          </form>{{else}}<span>Disabled</span>{{end}}
        </div>{{end}}
      </section>{{end}}{{end}}
      {{if .Problems}}<ul class="problems" aria-label="Manifest errors">{{range .Problems}}<li><strong>{{if .Pointer}}{{.Pointer}}: {{end}}</strong>{{.Message}}</li>{{end}}</ul>{{end}}
      <form method="post" action="{{if .Selected}}/app/developer/apps/update{{else}}/app/developer/apps/create{{end}}">
        <input type="hidden" name="_csrf" value="{{.CSRFToken}}">{{if .Selected}}<input type="hidden" name="app_id" value="{{.Selected.ID}}">{{end}}
        ` + appEditorMarkup + `
        <label class="field manifest-source" for="manifest">App manifest (JSON)<textarea id="manifest"{{if .Unsaved}} data-submitted{{end}} name="manifest" maxlength="1048576" spellcheck="false" required>{{.Manifest}}</textarea></label>
        <div class="actions app-save"><button class="button" type="submit">{{if .Selected}}Save manifest{{else}}Create app{{end}}</button><small data-unsaved{{if not .Unsaved}} hidden{{end}}>Unsaved changes</small></div>
      </form>
      {{if .Selected}}
      <section id="app-tokens" class="settings-group" aria-labelledby="app-token-title">
        <h3 id="app-token-title">App-Level Tokens</h3>
        <p>Open WebSocket connections or look up the installations behind an event. App-level tokens are separate from bot and user tokens.</p>
        {{if .TokenError}}<p role="alert">Token inventory unavailable. Reload to try again.</p>{{end}}
        <form method="post" action="/app/developer/apps/app-token"><input type="hidden" name="_csrf" value="{{.CSRFToken}}"><input type="hidden" name="app_id" value="{{.Selected.ID}}"><label class="field">App-level scopes<select name="scopes">
          {{if .Selected.SocketModeEnabled}}<option value="connections:write">connections:write</option>
          <option value="connections:write,authorizations:read">connections:write and authorizations:read</option>{{end}}
          <option value="authorizations:read">authorizations:read</option></select></label>
          <button class="button secondary" type="submit">Generate app-level token</button></form>
        {{if .AppTokens}}<form method="post" action="/app/developer/apps/app-token/revoke"><input type="hidden" name="_csrf" value="{{.CSRFToken}}"><input type="hidden" name="app_id" value="{{.Selected.ID}}"><button class="button secondary" type="submit">Revoke app-level tokens</button></form>
        <div class="app-tokens"><h3 id="app-tokens-heading">Issued app-level tokens</h3><table class="app-token-table" aria-labelledby="app-tokens-heading"><thead><tr><th scope="col">Token</th><th scope="col">Issued</th><th scope="col">Scopes</th><th scope="col">Status</th><th scope="col"><span class="visually-hidden">Actions</span></th></tr></thead><tbody>{{range .AppTokens}}<tr{{if .Revoked}} class="token-revoked"{{end}}><td><code>{{.ShortID}}…</code></td><td>{{.IssuedAt}}</td><td>{{if .Scopes}}{{.Scopes}}{{else}}—{{end}}</td><td>{{if .Revoked}}Revoked{{else}}Active{{end}}</td><td>{{if not .Revoked}}<form class="inline" method="post" action="/app/developer/apps/app-token/revoke-one"><input type="hidden" name="_csrf" value="{{$.CSRFToken}}"><input type="hidden" name="app_id" value="{{$.Selected.ID}}"><input type="hidden" name="token_id" value="{{.ID}}"><button class="button secondary" type="submit">Revoke</button></form>{{end}}</td></tr>{{end}}</tbody></table></div>{{end}}
      </section>
      <section id="collaborators" class="settings-group" aria-labelledby="collaborators-heading">
        <h3 id="collaborators-heading">Collaborators</h3>
        {{if .AccessError}}<p role="alert">Couldn’t load collaborators. Reload to try again.</p>{{else}}
        {{if .Manager}}<p>Managed by app <code>{{.Manager}}</code></p>{{end}}
        <p class="muted">Collaborators can edit this app’s configuration and manage app-level tokens.</p>
        <ul class="collaborator-list">{{range .Collaborators}}
          <li class="section-row"><span>{{if .Profile.DisplayName}}{{.Profile.DisplayName}} · {{end}}@{{.Name}}</span>
            {{if eq .ID $.Selected.OwnerID}}<span class="pill">Owner</span>{{else if $.IsOwner}}
              <form method="post" action="/app/developer/apps/collaborators">
                <input type="hidden" name="_csrf" value="{{$.CSRFToken}}"><input type="hidden" name="app_id" value="{{$.Selected.ID}}">
                <input type="hidden" name="user_id" value="{{.ID}}"><button class="button secondary" name="action" value="remove" aria-label="Remove @{{.Name}} as collaborator">Remove</button>
              </form>
            {{end}}
          </li>{{end}}
        </ul>
        {{if .IsOwner}}{{if .Candidates}}
        <form method="post" action="/app/developer/apps/collaborators">
          <input type="hidden" name="_csrf" value="{{.CSRFToken}}"><input type="hidden" name="app_id" value="{{.Selected.ID}}">
          <label class="field">Workspace member<select required name="user_id"><option value="">Choose a member</option>{{range .Candidates}}<option value="{{.ID}}">{{if .Profile.DisplayName}}{{.Profile.DisplayName}} · {{end}}@{{.Name}}</option>{{end}}</select></label>
          <button type="submit" class="button" name="action" value="add">Add collaborator</button>
        </form>{{else}}<p class="muted">No other eligible workspace members.</p>{{end}}{{end}}
        {{end}}
      </section>
      {{if .IsOwner}}<div class="distribution settings-group"><h3 id="distribution-heading">Distribution</h3><p class="muted">{{if eq .Selected.Distribution "public"}}This app is distributed: it can be installed in any workspace through its install flow.{{else}}This app is private: only its development workspace can install it. Activating public distribution needs a redirect URL in the manifest.{{end}}</p><form method="post" action="/app/developer/apps/distribution"><input type="hidden" name="_csrf" value="{{.CSRFToken}}"><input type="hidden" name="app_id" value="{{.Selected.ID}}">{{if eq .Selected.Distribution "public"}}<input type="hidden" name="public" value="false"><button class="button secondary" type="submit">Deactivate public distribution</button>{{else}}<input type="hidden" name="public" value="true"><button class="button" type="submit">Activate public distribution</button>{{end}}</form></div>
      <div class="external-auth settings-group"><h3 id="external-auth-heading">External authentication providers</h3><p class="muted">Declare an OAuth provider so members can connect an account at an outside service. The client secret is stored encrypted and never shown again.</p><form method="post" action="/app/developer/apps/external-auth"><input type="hidden" name="_csrf" value="{{.CSRFToken}}"><input type="hidden" name="app_id" value="{{.Selected.ID}}"><label class="field">Provider name<input name="name" maxlength="80" required></label><label class="field">Provider client ID<input name="client_id" required></label><label class="field">Provider client secret<input name="client_secret" type="password" required></label><label class="field">Authorization URL<input name="authorization_url" type="url" placeholder="https://provider.example/oauth/authorize" required></label><label class="field">Token URL<input name="token_url" type="url" placeholder="https://provider.example/oauth/token" required></label><label class="field">Scopes (space separated)<input name="scopes" placeholder="read write"></label><button class="button secondary" type="submit">Save provider</button></form></div><form method="post" action="/app/developer/apps/delete"><input type="hidden" name="_csrf" value="{{.CSRFToken}}"><input type="hidden" name="app_id" value="{{.Selected.ID}}"><button class="button danger" type="submit">Delete app</button></form>{{end}}{{end}}
    </section>
  </div>
</main>{{template "shell-close" .Shell}}
{{end}}
{{define "scripts"}}` + shellScript + searchSuggestionsScript + developerAppsScript + appEditorScript + `{{end}}`

var developerAppsTemplate = mustPage(developerAppsMarkup)

func (h Handler) developerApps(w http.ResponseWriter, r *http.Request) {
	principal, csrf, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	message := map[string]string{"added": "Collaborator added.", "removed": "Collaborator removed. Rotate any app secrets and tokens they could access."}[r.URL.Query().Get("access")]
	h.renderDeveloperApps(w, r, principal, csrf, r.URL.Query().Get("app"), "", message, nil, nil, http.StatusOK)
}

// WebKit retains the method of the original POST response when History API
// replaces its URL, so refreshing a one-time credential page can POST the safe
// app URL. This endpoint is deliberately read-only: it authenticates and
// converts that retained-method reload into the canonical GET without
// repeating app creation or returning the secret again.
//
// It still requires the CSRF token, like every other POST: the reload re-sends
// the original form, token included, so a genuine reload passes, and the route
// is not left as the one POST a cross-site page may drive with the session.
func (h Handler) reloadDeveloperApps(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.developerPrincipal(w, r); !ok {
		return
	}
	if !h.requireCSRF(w, r) {
		return
	}
	target := "/app/developer/apps"
	if appID := strings.TrimSpace(r.URL.Query().Get("app")); appID != "" {
		target += "?app=" + url.QueryEscape(appID)
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (h Handler) createDeveloperApp(w http.ResponseWriter, r *http.Request) {
	h.mutateDeveloperApp(w, r, false)
}

func (h Handler) updateDeveloperApp(w http.ResponseWriter, r *http.Request) {
	h.mutateDeveloperApp(w, r, true)
}

func (h Handler) mutateDeveloperApp(w http.ResponseWriter, r *http.Request, updating bool) {
	principal, csrf, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	fields, ok := h.decodeMutation(w, r, "The app manifest was not changed.")
	if !ok {
		return
	}
	manifest, appID := fields["manifest"], strings.TrimSpace(fields["app_id"])
	configuration, err := h.Messages.IssueAppConfigurationToken(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		h.renderDeveloperApps(w, r, principal, csrf, appID, manifest, "A configuration token could not be issued. Try again.", nil, nil, http.StatusServiceUnavailable)
		return
	}
	problems, err := h.Messages.ValidateAppManifest(r.Context(), configuration.Token, appID, manifest)
	if err != nil {
		h.renderDeveloperApps(w, r, principal, csrf, appID, manifest, developerAppError(err), nil, nil, developerAppStatus(err))
		return
	}
	if len(problems) != 0 {
		h.renderDeveloperApps(w, r, principal, csrf, appID, manifest, "Fix the manifest errors below.", problems, nil, http.StatusBadRequest)
		return
	}
	if updating {
		app, err := h.Messages.UpdateAppFromManifest(r.Context(), configuration.Token, domain.AppID(appID), manifest)
		if err != nil {
			h.renderDeveloperApps(w, r, principal, csrf, appID, manifest, developerAppError(err), nil, nil, developerAppStatus(err))
			return
		}
		h.renderDeveloperApps(w, r, principal, csrf, string(app.ID), "", "Manifest saved.", nil, nil, http.StatusOK)
		return
	}
	app, credentials, err := h.Messages.CreateAppFromManifest(r.Context(), configuration.Token, manifest, "")
	if err != nil {
		h.renderDeveloperApps(w, r, principal, csrf, "", manifest, developerAppError(err), nil, nil, developerAppStatus(err))
		return
	}
	h.renderDeveloperApps(w, r, principal, csrf, string(app.ID), "", "App created.", nil, &credentials, http.StatusCreated)
}

func (h Handler) deleteDeveloperApp(w http.ResponseWriter, r *http.Request) {
	principal, _, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	fields, ok := h.decodeMutation(w, r, "The app was not deleted.")
	if !ok {
		return
	}
	configuration, err := h.Messages.IssueAppConfigurationToken(r.Context(), principal.WorkspaceID, principal.UserID)
	if err == nil {
		err = h.Messages.DeleteDeveloperApp(r.Context(), configuration.Token, domain.AppID(strings.TrimSpace(fields["app_id"])))
	}
	if err != nil {
		h.writeMutationError(w, r, developerAppStatus(err), "The app was not deleted", developerAppError(err))
		return
	}
	http.Redirect(w, r, "/app/developer/apps", http.StatusSeeOther)
}

func (h Handler) setDeveloperAppDistribution(w http.ResponseWriter, r *http.Request) {
	principal, _, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	fields, ok := h.decodeMutation(w, r, "The app distribution was not changed.")
	if !ok {
		return
	}
	appID := strings.TrimSpace(fields["app_id"])
	public := strings.TrimSpace(fields["public"]) == "true"
	configuration, err := h.Messages.IssueAppConfigurationToken(r.Context(), principal.WorkspaceID, principal.UserID)
	if err == nil {
		_, err = h.Messages.SetAppDistribution(r.Context(), configuration.Token, domain.AppID(appID), public)
	}
	if err != nil {
		h.writeMutationError(w, r, developerAppStatus(err), "The app distribution was not changed", developerAppError(err))
		return
	}
	http.Redirect(w, r, "/app/developer/apps?app="+url.QueryEscape(appID), http.StatusSeeOther)
}

func (h Handler) issueDeveloperConfigurationToken(w http.ResponseWriter, r *http.Request) {
	principal, csrf, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	fields, ok := h.decodeMutation(w, r, "No configuration token was issued.")
	if !ok {
		return
	}
	selectedID := strings.TrimSpace(fields["app_id"])
	configuration, err := h.Messages.IssueAppConfigurationToken(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		h.renderDeveloperApps(w, r, principal, csrf, selectedID, "", "A configuration token could not be issued. Try again.", nil, nil, http.StatusServiceUnavailable)
		return
	}
	h.renderDeveloperApps(w, r, principal, csrf, selectedID, "", "Configuration token issued.", nil, nil, http.StatusCreated, &configuration)
}

func (h Handler) issueDeveloperAppToken(w http.ResponseWriter, r *http.Request) {
	principal, csrf, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	fields, ok := h.decodeMutation(w, r, "No app-level token was issued.")
	if !ok {
		return
	}
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	token, err := h.Messages.IssueDeveloperAppToken(r.Context(), principal.WorkspaceID, principal.UserID, appID, strings.Split(fields["scopes"], ","))
	if err != nil {
		h.renderDeveloperApps(w, r, principal, csrf, string(appID), "", developerAppError(err), nil, nil, developerAppStatus(err))
		return
	}
	h.renderDeveloperAppsWithToken(w, r, principal, csrf, appID, token)
}

func (h Handler) revokeDeveloperAppTokens(w http.ResponseWriter, r *http.Request) {
	principal, _, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	fields, ok := h.decodeMutation(w, r, "The app-level tokens were not revoked.")
	if !ok {
		return
	}
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	if err := h.Messages.RevokeDeveloperAppTokens(r.Context(), principal.WorkspaceID, principal.UserID, appID); err != nil {
		h.writeMutationError(w, r, developerAppStatus(err), "The app-level tokens were not revoked", developerAppError(err))
		return
	}
	http.Redirect(w, r, "/app/developer/apps?app="+url.QueryEscape(string(appID)), http.StatusSeeOther)
}

func (h Handler) revokeDeveloperAppToken(w http.ResponseWriter, r *http.Request) {
	principal, _, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	fields, ok := h.decodeMutation(w, r, "The app-level token was not revoked.")
	if !ok {
		return
	}
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	tokenID := strings.TrimSpace(fields["token_id"])
	if err := h.Messages.RevokeDeveloperAppToken(r.Context(), principal.WorkspaceID, principal.UserID, appID, tokenID); err != nil {
		h.writeMutationError(w, r, developerAppStatus(err), "The app-level token was not revoked", developerAppError(err))
		return
	}
	http.Redirect(w, r, "/app/developer/apps?app="+url.QueryEscape(string(appID)), http.StatusSeeOther)
}

func (h Handler) renderDeveloperAppsWithToken(w http.ResponseWriter, r *http.Request, principal auth.Principal, csrf string, appID domain.AppID, token domain.AppTokenCredentials) {
	apps, err := h.Messages.ListDeveloperApps(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			h.writePageError(w, http.StatusForbidden, "Developer access unavailable", "Only full workspace members can manage apps.")
			return
		}
		h.writePageError(w, http.StatusServiceUnavailable, "Apps are temporarily unavailable", "The app store could not be read. Try again.")
		return
	}
	app, manifest, err := h.Messages.GetDeveloperApp(r.Context(), principal.WorkspaceID, principal.UserID, appID)
	if err != nil {
		h.writePageError(w, developerAppStatus(err), "The token was issued but the app could not be rendered", developerAppError(err))
		return
	}
	data := developerAppsData{Apps: apps, Selected: &app, Manifest: manifest, CSRFToken: csrf, Notice: "App-level token generated.", AppToken: &token}
	setDeveloperAppLinks(&data, app, manifest)
	h.loadDeveloperSettings(r, principal, &data)
	data.Shell = h.newShell(r, principal, shellRequest{Destination: ""})
	h.writeHTML(w, developerAppsTemplate, data, http.StatusCreated, "app console rendering unavailable")
}

func (h Handler) developerPrincipal(w http.ResponseWriter, r *http.Request) (auth.Principal, string, bool) {
	principal, err := h.Authenticator.Authenticate(r)
	if err != nil {
		if r.Method == http.MethodGet && errors.Is(err, auth.ErrNotAuthenticated) && h.Login != nil {
			http.Redirect(w, r, h.signInTarget(r), http.StatusSeeOther)
			return auth.Principal{}, "", false
		}
		h.writeAuthError(w, r, err)
		return auth.Principal{}, "", false
	}
	cookie, err := r.Cookie(auth.SessionCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		h.writeAuthError(w, r, auth.ErrNotAuthenticated)
		return auth.Principal{}, "", false
	}
	return principal, auth.CSRFToken(cookie.Value), true
}

func (h Handler) renderDeveloperApps(w http.ResponseWriter, r *http.Request, principal auth.Principal, csrf, selectedID, submittedManifest, message string, problems []appmanifest.Error, credentials *domain.AppCredentials, status int, configuration ...*domain.AppConfigurationCredentials) {
	apps, err := h.Messages.ListDeveloperApps(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			h.writePageError(w, http.StatusForbidden, "Developer access unavailable", "Only full workspace members can manage apps.")
			return
		}
		h.writePageError(w, http.StatusServiceUnavailable, "Apps are temporarily unavailable", "The app store could not be read. Try again.")
		return
	}
	data := developerAppsData{Apps: apps, CSRFToken: csrf, Manifest: starterAppManifest, Problems: problems, Credentials: credentials}
	if len(configuration) != 0 {
		data.Configuration = configuration[0]
	}
	if strings.TrimSpace(selectedID) != "" {
		app, manifest, err := h.Messages.GetDeveloperApp(r.Context(), principal.WorkspaceID, principal.UserID, domain.AppID(strings.TrimSpace(selectedID)))
		if err != nil {
			data.Error = developerAppError(err)
			status = developerAppStatus(err)
		} else {
			data.Selected = &app
			data.Manifest = manifest
			setDeveloperAppLinks(&data, app, manifest)
		}
	}
	if submittedManifest != "" {
		data.Unsaved = submittedManifest != data.Manifest
		data.Manifest = submittedManifest
	}
	if status >= http.StatusBadRequest {
		if message != "" {
			data.Error = message
		}
	} else {
		data.Notice = message
	}
	h.loadDeveloperSettings(r, principal, &data)
	data.Shell = h.newShell(r, principal, shellRequest{Destination: ""})
	h.writeHTML(w, developerAppsTemplate, data, status, "app console rendering unavailable")
}

func setDeveloperAppLinks(data *developerAppsData, app domain.App, manifest string) {
	data.DeliveryURL = "/app/developer/apps/delivery?app=" + url.QueryEscape(string(app.ID))
	parsed, problems := appmanifest.Parse(manifest)
	if len(problems) != 0 {
		return
	}
	data.CanInstall = len(parsed.BotScopes)+len(parsed.UserScopes) > 0
	if data.CanInstall && len(parsed.RedirectURLs) != 0 {
		values := url.Values{
			"client_id":    {app.ClientID},
			"redirect_uri": {parsed.RedirectURLs[0]},
		}
		if len(parsed.BotScopes) != 0 {
			values.Set("scope", strings.Join(parsed.BotScopes, ","))
		}
		if len(parsed.UserScopes) != 0 {
			values.Set("user_scope", strings.Join(parsed.UserScopes, ","))
		}
		data.InstallURL = "/oauth/v2/authorize?" + values.Encode()
	}
	if parsed.IsHosted && parsed.FunctionRuntime == "slack" && len(parsed.Datastores) != 0 {
		names := make([]string, 0, len(parsed.Datastores))
		for name := range parsed.Datastores {
			names = append(names, name)
		}
		slices.Sort(names)
		data.DatastoreURL = "/app/developer/apps/datastore?" + url.Values{
			"app":       {string(app.ID)},
			"datastore": {names[0]},
		}.Encode()
	}
}

func developerAppStatus(err error) int {
	switch {
	case errors.Is(err, domain.ErrInvalidAppManifest), errors.Is(err, domain.ErrAppNotDistributable), errors.Is(err, domain.ErrInvalidExternalAuthProvider):
		return http.StatusBadRequest
	case errors.Is(err, domain.ErrExternalAuthConnection):
		return http.StatusBadGateway
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrAlreadyExists):
		return http.StatusConflict
	case errors.Is(err, store.ErrInvalidArgument):
		return http.StatusBadRequest
	default:
		return http.StatusServiceUnavailable
	}
}

func developerAppError(err error) string {
	switch {
	case errors.Is(err, domain.ErrInvalidAppManifest):
		return "Check the Events Request URL. It must accept the signed verification request and reply with the challenge."
	case errors.Is(err, domain.ErrAppNotDistributable):
		return "Add a redirect URL to the manifest before activating public distribution: an install has nowhere to return to without one."
	case errors.Is(err, domain.ErrInvalidExternalAuthProvider):
		return "A provider needs a name, a client ID and secret, and https authorization and token URLs."
	case errors.Is(err, domain.ErrExternalAuthConnection):
		return "The provider did not complete the connection. Try again."
	case errors.Is(err, store.ErrNotFound):
		return "That app is not available. It may have been deleted or belong to another developer."
	case errors.Is(err, store.ErrConflict):
		return "The app changed while you were editing it. Reload it and apply your changes again."
	case errors.Is(err, store.ErrAlreadyExists):
		return "An app with those identifiers already exists."
	case errors.Is(err, store.ErrInvalidArgument):
		return "The app request is invalid."
	default:
		return "The app store is temporarily unavailable. Try again."
	}
}
func (h Handler) loadCollaborators(r *http.Request, p auth.Principal, data *developerAppsData) error {
	access, err := h.Messages.ManageAppAccess(r.Context(), domain.AppAccessRequest{WorkspaceID: p.WorkspaceID, Actor: p.UserID, AppID: data.Selected.ID, Action: "list"})
	if err != nil {
		return err
	}
	data.Manager = access.Manager
	req := domain.PageRequest{Limit: 200}
	seen := make(map[domain.Cursor]bool)
	for {
		if seen[req.Cursor] {
			return domain.ErrInvalidCursor
		}
		seen[req.Cursor] = true
		page, err := h.Messages.Users(r.Context(), p.WorkspaceID, p.UserID, req)
		if err != nil {
			return err
		}
		for _, u := range page.Users {
			if access.Includes(u.ID) {
				data.Collaborators = append(data.Collaborators, u)
			} else if data.IsOwner && !u.Deleted && !u.IsSlackbot() && !u.IsBot() && !u.Restricted && !u.UltraRestricted {
				data.Candidates = append(data.Candidates, u)
			}
		}
		if !page.HasMore {
			return nil
		}
		req.Cursor = page.NextCursor
	}
}

func (h Handler) changeCollaborator(w http.ResponseWriter, r *http.Request) {
	p, csrf, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	f, ok := h.decodeMutation(w, r, "The collaborator list was not changed.")
	if !ok {
		return
	}
	action := f["action"]
	if action != "add" && action != "remove" {
		h.writeMutationError(w, r, http.StatusBadRequest, "Unknown action", "Choose Add or Remove.")
		return
	}
	_, err := h.Messages.ManageAppAccess(r.Context(), domain.AppAccessRequest{WorkspaceID: p.WorkspaceID, Actor: p.UserID, AppID: domain.AppID(f["app_id"]), Action: action, Target: domain.UserID(f["user_id"])})
	if err != nil {
		h.renderDeveloperApps(w, r, p, csrf, f["app_id"], "", "Couldn’t change collaborators. Check the member and your access, then try again.", nil, nil, http.StatusBadRequest)
		return
	}
	result := "added"
	if action == "remove" {
		result = "removed"
	}
	http.Redirect(w, r, "/app/developer/apps?app="+url.QueryEscape(f["app_id"])+"&access="+result+"#collaborators", http.StatusSeeOther)
}
