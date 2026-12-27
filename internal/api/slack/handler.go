package slack

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sameoldchat/sameoldchat/internal/appmanifest"
	"github.com/sameoldchat/sameoldchat/internal/auth"
	"github.com/sameoldchat/sameoldchat/internal/bearer"
	"github.com/sameoldchat/sameoldchat/internal/blockkit"
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/events"
	chatapi "github.com/sameoldchat/sameoldchat/internal/modules/chat/api"

	"github.com/sameoldchat/sameoldchat/internal/slackemoji"
	"github.com/sameoldchat/sameoldchat/internal/slackobject"
	"github.com/sameoldchat/sameoldchat/internal/socketmode"
	"github.com/sameoldchat/sameoldchat/internal/store"
	"github.com/sameoldchat/sameoldchat/internal/thumbnail"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type Handler struct {
	Messages      chatapi.Service
	Authenticator auth.Authenticator
	// appAuthenticator and socketMode are fixed at construction (see
	// WithAppAuthenticator and WithSocketMode). Register binds every route to
	// a copy of the Handler, so a field assigned after Register is invisible to
	// the routes: cmd/server configured Socket Mode after Register and answered
	// every apps.connections.open with socket_mode_unavailable, while the
	// qualification fixture, which configured it first, passed. Unexported
	// fields set only by construction options make that ordering impossible.
	appAuthenticator auth.Authenticator
	socketMode       *socketmode.Service
	// Limiter enforces the Web API rate-limiting contract over every /api/
	// route, and the per-webhook allowance over incoming webhooks, when set.
	// Production wiring sets it; a zero Handler serves unlimited, which is what
	// the package's own request-shaped tests rely on.
	Limiter *RateLimiter
	// PublicURL is the absolute origin clients reach this server on. Every
	// URL the transport emits — file downloads, the v2 upload URL, the OAuth
	// authorize URL, message permalinks, auth.test's url — is built on it; see
	// origin.go. Empty means the request's own origin.
	PublicURL string
}

var errAccessLogging = errors.New("access logging failed")

// errAdminScopeNeedsUserToken is a bot token presented to a method that needs
// an admin scope. Slack grants admin scopes to user tokens only, so it answers
// every such method with not_allowed_token_type, whatever scopes the bot holds.
var errAdminScopeNeedsUserToken = errors.New("admin scopes are granted to user tokens only")

const oauthTokenLifetime = 12 * time.Hour

// HandlerOption configures a Handler at construction, before any route can
// capture it.
type HandlerOption func(*Handler) error

// WithAppAuthenticator authenticates app-level (xapp-) tokens, which
// apps.event.authorizations.list and apps.connections.open accept.
func WithAppAuthenticator(authenticator auth.Authenticator) HandlerOption {
	return func(h *Handler) error {
		if authenticator == nil {
			return errors.New("Slack API app-token authenticator is nil")
		}
		h.appAuthenticator = authenticator
		return nil
	}
}

// WithSocketMode serves apps.connections.open from service. It requires
// WithAppAuthenticator: an app-level token is the method's only credential,
// and a Socket Mode service nobody can authenticate to is a permanently
// broken feature that would otherwise be reported as a transient outage.
func WithSocketMode(service socketmode.Service) HandlerOption {
	return func(h *Handler) error {
		if service.Store == nil {
			return errors.New("Slack API Socket Mode requires a connection store")
		}
		h.socketMode = &service
		return nil
	}
}

func NewHandler(messages chatapi.Service, authenticator auth.Authenticator, options ...HandlerOption) (Handler, error) {
	if messages == nil {
		return Handler{}, errors.New("Slack API requires a chat service")
	}
	if authenticator == nil {
		return Handler{}, errors.New("Slack API requires an authenticator")
	}
	handler := Handler{Messages: messages, Authenticator: authenticator}
	for _, option := range options {
		if err := option(&handler); err != nil {
			return Handler{}, err
		}
	}
	if handler.socketMode != nil && handler.appAuthenticator == nil {
		return Handler{}, errors.New("Slack API Socket Mode requires an app-token authenticator")
	}
	return handler, nil
}

func (h Handler) Register(mux *http.ServeMux) {
	// The Web API registers on an inner mux that one /api/ route fronts: the
	// OAuth scope headers wrap every method, and the limiter, when set, answers
	// a limited request before any route handler — including the
	// unknown-method catch-all — runs. Only /api/ is delegated: the surfaces
	// outside it (incoming webhooks, external upload URLs, public file and photo
	// URLs) register on the outer mux. Registering them on the inner mux, as
	// this once did, left every one of them answering 404 in the default
	// rate-limited production configuration.
	api := http.NewServeMux()
	h.registerWebAPI(api)
	h.registerAdminAppPermissions(api)
	var front http.Handler = api
	if h.Limiter != nil {
		front = h.Limiter.Middleware(front)
	}
	mux.Handle("/api/", withOAuthScopeHeaders(front))
	h.registerSurfaces(mux)
}

// registerWebAPI registers every Web API method for both GET and POST. Slack
// accepts either verb for every method — python-slack-sdk's AsyncWebClient,
// for one, sends GET for dnd.setSnooze, users.deletePhoto and others — so a
// method registered for one verb answered the other with unknown_method.
// TestEveryWebAPIMethodAcceptsGETAndPOST holds every pair together.
func (h Handler) registerWebAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/api.test", h.apiTest)
	mux.HandleFunc("POST /api/api.test", h.apiTest)
	mux.HandleFunc("GET /api/blocks.validate", h.blocksValidate)
	mux.HandleFunc("POST /api/blocks.validate", h.blocksValidate)
	mux.HandleFunc("GET /api/auth.test", h.authTest)
	mux.HandleFunc("POST /api/auth.test", h.authTest)
	mux.HandleFunc("GET /api/auth.teams.list", h.authTeamsList)
	mux.HandleFunc("POST /api/auth.teams.list", h.authTeamsList)
	mux.HandleFunc("GET /api/oauth.access", h.oauthAccess)
	mux.HandleFunc("POST /api/oauth.access", h.oauthAccess)
	mux.HandleFunc("GET /api/oauth.token", h.oauthAccess)
	mux.HandleFunc("POST /api/oauth.token", h.oauthAccess)
	mux.HandleFunc("GET /api/oauth.v2.access", h.oauthV2Access)
	mux.HandleFunc("POST /api/oauth.v2.access", h.oauthV2Access)
	mux.HandleFunc("GET /api/oauth.v2.exchange", h.oauthV2ExchangeToken)
	mux.HandleFunc("POST /api/oauth.v2.exchange", h.oauthV2ExchangeToken)
	mux.HandleFunc("GET /api/oauth.v2.beginShortTokenRotation", h.oauthV2BeginShortTokenRotation)
	mux.HandleFunc("POST /api/oauth.v2.beginShortTokenRotation", h.oauthV2BeginShortTokenRotation)
	mux.HandleFunc("GET /api/oauth.v2.completeShortTokenRotation", h.oauthV2CompleteShortTokenRotation)
	mux.HandleFunc("POST /api/oauth.v2.completeShortTokenRotation", h.oauthV2CompleteShortTokenRotation)
	mux.HandleFunc("GET /api/oauth.v2.user.access", h.oauthV2UserAccess)
	mux.HandleFunc("POST /api/oauth.v2.user.access", h.oauthV2UserAccess)
	mux.HandleFunc("GET /api/auth.revoke", h.authRevoke)
	mux.HandleFunc("POST /api/auth.revoke", h.authRevoke)
	mux.HandleFunc("GET /api/apps.permissions.info", h.appsPermissionsInfo)
	mux.HandleFunc("POST /api/apps.permissions.info", h.appsPermissionsInfo)
	mux.HandleFunc("GET /api/apps.permissions.scopes.list", h.appsPermissionsScopesList)
	mux.HandleFunc("POST /api/apps.permissions.scopes.list", h.appsPermissionsScopesList)
	mux.HandleFunc("GET /api/apps.permissions.resources.list", h.appsPermissionsResourcesList)
	mux.HandleFunc("POST /api/apps.permissions.resources.list", h.appsPermissionsResourcesList)
	mux.HandleFunc("GET /api/apps.permissions.users.list", h.appsPermissionsUsersList)
	mux.HandleFunc("POST /api/apps.permissions.users.list", h.appsPermissionsUsersList)
	mux.HandleFunc("GET /api/apps.permissions.request", h.appsPermissionsRequest)
	mux.HandleFunc("POST /api/apps.permissions.request", h.appsPermissionsRequest)
	mux.HandleFunc("GET /api/apps.permissions.users.request", h.appsPermissionsUsersRequest)
	mux.HandleFunc("POST /api/apps.permissions.users.request", h.appsPermissionsUsersRequest)
	mux.HandleFunc("GET /api/views.open", h.viewsOpen)
	mux.HandleFunc("POST /api/views.open", h.viewsOpen)
	mux.HandleFunc("GET /api/views.publish", h.viewsPublish)
	mux.HandleFunc("POST /api/views.publish", h.viewsPublish)
	mux.HandleFunc("GET /api/views.push", h.viewsPush)
	mux.HandleFunc("POST /api/views.push", h.viewsPush)
	mux.HandleFunc("GET /api/views.update", h.viewsUpdate)
	mux.HandleFunc("POST /api/views.update", h.viewsUpdate)
	mux.HandleFunc("GET /api/workflows.stepCompleted", h.workflowStepCompleted)
	mux.HandleFunc("POST /api/workflows.stepCompleted", h.workflowStepCompleted)
	mux.HandleFunc("GET /api/workflows.stepFailed", h.workflowStepFailed)
	mux.HandleFunc("POST /api/workflows.stepFailed", h.workflowStepFailed)
	mux.HandleFunc("GET /api/workflows.updateStep", h.workflowUpdateStep)
	mux.HandleFunc("POST /api/workflows.updateStep", h.workflowUpdateStep)
	mux.HandleFunc("GET /api/functions.completeSuccess", h.functionsCompleteSuccess)
	mux.HandleFunc("POST /api/functions.completeSuccess", h.functionsCompleteSuccess)
	mux.HandleFunc("GET /api/functions.completeError", h.functionsCompleteError)
	mux.HandleFunc("POST /api/functions.completeError", h.functionsCompleteError)
	mux.HandleFunc("GET /api/functions.distributions.permissions.add", h.functionsDistributionsPermissionsAdd)
	mux.HandleFunc("POST /api/functions.distributions.permissions.add", h.functionsDistributionsPermissionsAdd)
	mux.HandleFunc("GET /api/functions.distributions.permissions.list", h.functionsDistributionsPermissionsList)
	mux.HandleFunc("POST /api/functions.distributions.permissions.list", h.functionsDistributionsPermissionsList)
	mux.HandleFunc("GET /api/functions.distributions.permissions.remove", h.functionsDistributionsPermissionsRemove)
	mux.HandleFunc("POST /api/functions.distributions.permissions.remove", h.functionsDistributionsPermissionsRemove)
	mux.HandleFunc("GET /api/functions.distributions.permissions.set", h.functionsDistributionsPermissionsSet)
	mux.HandleFunc("POST /api/functions.distributions.permissions.set", h.functionsDistributionsPermissionsSet)
	mux.HandleFunc("GET /api/functions.workflows.steps.list", h.functionsWorkflowsStepsList)
	mux.HandleFunc("POST /api/functions.workflows.steps.list", h.functionsWorkflowsStepsList)
	mux.HandleFunc("GET /api/workflows.featured.add", h.workflowsFeaturedAdd)
	mux.HandleFunc("POST /api/workflows.featured.add", h.workflowsFeaturedAdd)
	mux.HandleFunc("GET /api/workflows.featured.list", h.workflowsFeaturedList)
	mux.HandleFunc("POST /api/workflows.featured.list", h.workflowsFeaturedList)
	mux.HandleFunc("GET /api/workflows.featured.remove", h.workflowsFeaturedRemove)
	mux.HandleFunc("POST /api/workflows.featured.remove", h.workflowsFeaturedRemove)
	mux.HandleFunc("GET /api/workflows.featured.set", h.workflowsFeaturedSet)
	mux.HandleFunc("POST /api/workflows.featured.set", h.workflowsFeaturedSet)
	mux.HandleFunc("GET /api/workflows.triggers.permissions.add", h.workflowsTriggersPermissionsAdd)
	mux.HandleFunc("POST /api/workflows.triggers.permissions.add", h.workflowsTriggersPermissionsAdd)
	mux.HandleFunc("GET /api/workflows.triggers.permissions.list", h.workflowsTriggersPermissionsList)
	mux.HandleFunc("POST /api/workflows.triggers.permissions.list", h.workflowsTriggersPermissionsList)
	mux.HandleFunc("GET /api/workflows.triggers.permissions.remove", h.workflowsTriggersPermissionsRemove)
	mux.HandleFunc("POST /api/workflows.triggers.permissions.remove", h.workflowsTriggersPermissionsRemove)
	mux.HandleFunc("GET /api/workflows.triggers.permissions.set", h.workflowsTriggersPermissionsSet)
	mux.HandleFunc("POST /api/workflows.triggers.permissions.set", h.workflowsTriggersPermissionsSet)
	mux.HandleFunc("GET /api/dialog.open", h.dialogOpen)
	mux.HandleFunc("POST /api/dialog.open", h.dialogOpen)
	mux.HandleFunc("GET /api/apps.event.authorizations.list", h.appsEventAuthorizationsList)
	mux.HandleFunc("POST /api/apps.event.authorizations.list", h.appsEventAuthorizationsList)
	mux.HandleFunc("GET /api/apps.manifest.create", h.appsManifestCreate)
	mux.HandleFunc("POST /api/apps.manifest.create", h.appsManifestCreate)
	mux.HandleFunc("GET /api/apps.manifest.delete", h.appsManifestDelete)
	mux.HandleFunc("POST /api/apps.manifest.delete", h.appsManifestDelete)
	mux.HandleFunc("GET /api/apps.manifest.export", h.appsManifestExport)
	mux.HandleFunc("POST /api/apps.manifest.export", h.appsManifestExport)
	mux.HandleFunc("GET /api/apps.manifest.update", h.appsManifestUpdate)
	mux.HandleFunc("POST /api/apps.manifest.update", h.appsManifestUpdate)
	mux.HandleFunc("GET /api/apps.manifest.validate", h.appsManifestValidate)
	mux.HandleFunc("POST /api/apps.manifest.validate", h.appsManifestValidate)
	mux.HandleFunc("GET /api/apps.uninstall", h.appsUninstall)
	mux.HandleFunc("POST /api/apps.uninstall", h.appsUninstall)
	mux.HandleFunc("GET /api/tooling.tokens.rotate", h.toolingTokensRotate)
	mux.HandleFunc("POST /api/tooling.tokens.rotate", h.toolingTokensRotate)
	mux.HandleFunc("GET /api/team.info", h.teamInfo)
	mux.HandleFunc("POST /api/team.info", h.teamInfo)
	mux.HandleFunc("GET /api/team.preferences.list", h.teamPreferencesList)
	mux.HandleFunc("POST /api/team.preferences.list", h.teamPreferencesList)
	mux.HandleFunc("GET /api/rtm.connect", h.rtmConnect)
	mux.HandleFunc("POST /api/rtm.connect", h.rtmConnect)
	mux.HandleFunc("GET /api/rtm.start", h.rtmConnect)
	mux.HandleFunc("POST /api/rtm.start", h.rtmConnect)
	mux.HandleFunc("GET /api/apps.connections.open", h.appsConnectionsOpen)
	mux.HandleFunc("POST /api/apps.connections.open", h.appsConnectionsOpen)
	mux.HandleFunc("GET /api/apps.datastore.put", h.appsDatastorePut)
	mux.HandleFunc("POST /api/apps.datastore.put", h.appsDatastorePut)
	mux.HandleFunc("GET /api/apps.datastore.update", h.appsDatastoreUpdate)
	mux.HandleFunc("POST /api/apps.datastore.update", h.appsDatastoreUpdate)
	mux.HandleFunc("GET /api/apps.datastore.get", h.appsDatastoreGet)
	mux.HandleFunc("POST /api/apps.datastore.get", h.appsDatastoreGet)
	mux.HandleFunc("GET /api/apps.datastore.query", h.appsDatastoreQuery)
	mux.HandleFunc("POST /api/apps.datastore.query", h.appsDatastoreQuery)
	mux.HandleFunc("GET /api/apps.datastore.count", h.appsDatastoreCount)
	mux.HandleFunc("POST /api/apps.datastore.count", h.appsDatastoreCount)
	mux.HandleFunc("GET /api/apps.datastore.delete", h.appsDatastoreDelete)
	mux.HandleFunc("POST /api/apps.datastore.delete", h.appsDatastoreDelete)
	mux.HandleFunc("GET /api/apps.datastore.bulkPut", h.appsDatastoreBulkPut)
	mux.HandleFunc("POST /api/apps.datastore.bulkPut", h.appsDatastoreBulkPut)
	mux.HandleFunc("GET /api/apps.datastore.bulkGet", h.appsDatastoreBulkGet)
	mux.HandleFunc("POST /api/apps.datastore.bulkGet", h.appsDatastoreBulkGet)
	mux.HandleFunc("GET /api/apps.datastore.bulkDelete", h.appsDatastoreBulkDelete)
	mux.HandleFunc("POST /api/apps.datastore.bulkDelete", h.appsDatastoreBulkDelete)
	mux.HandleFunc("GET /api/bots.info", h.botsInfo)
	mux.HandleFunc("POST /api/bots.info", h.botsInfo)
	mux.HandleFunc("GET /api/migration.exchange", h.migrationExchange)
	mux.HandleFunc("POST /api/migration.exchange", h.migrationExchange)
	mux.HandleFunc("GET /api/team.externalTeams.list", h.externalTeamsList)
	mux.HandleFunc("POST /api/team.externalTeams.list", h.externalTeamsList)
	mux.HandleFunc("GET /api/team.externalTeams.disconnect", h.externalTeamsDisconnect)
	mux.HandleFunc("POST /api/team.externalTeams.disconnect", h.externalTeamsDisconnect)
	mux.HandleFunc("GET /api/team.billableInfo", h.teamBillableInfo)
	mux.HandleFunc("POST /api/team.billableInfo", h.teamBillableInfo)
	mux.HandleFunc("GET /api/team.profile.get", h.teamProfileGet)
	mux.HandleFunc("POST /api/team.profile.get", h.teamProfileGet)
	mux.HandleFunc("GET /api/team.accessLogs", h.accessLogs)
	mux.HandleFunc("POST /api/team.accessLogs", h.accessLogs)
	mux.HandleFunc("GET /api/team.integrationLogs", h.integrationLogs)
	mux.HandleFunc("POST /api/team.integrationLogs", h.integrationLogs)
	mux.HandleFunc("GET /api/admin.users.list", h.adminUsersList)
	mux.HandleFunc("POST /api/admin.users.list", h.adminUsersList)
	mux.HandleFunc("GET /api/admin.users.remove", h.adminUsersRemove)
	mux.HandleFunc("POST /api/admin.users.remove", h.adminUsersRemove)
	mux.HandleFunc("GET /api/admin.users.session.invalidate", h.adminUsersSessionInvalidate)
	mux.HandleFunc("POST /api/admin.users.session.invalidate", h.adminUsersSessionInvalidate)
	mux.HandleFunc("GET /api/admin.users.session.reset", h.adminUsersSessionReset)
	mux.HandleFunc("POST /api/admin.users.session.reset", h.adminUsersSessionReset)
	mux.HandleFunc("GET /api/admin.apps.uninstall", h.adminAppsUninstall)
	mux.HandleFunc("POST /api/admin.apps.uninstall", h.adminAppsUninstall)
	mux.HandleFunc("GET /api/admin.apps.requests.cancel", h.adminAppRequestCancel)
	mux.HandleFunc("POST /api/admin.apps.requests.cancel", h.adminAppRequestCancel)
	mux.HandleFunc("GET /api/users.discoverableContacts.lookup", h.usersDiscoverableContacts)
	mux.HandleFunc("POST /api/users.discoverableContacts.lookup", h.usersDiscoverableContacts)
	mux.HandleFunc("GET /api/admin.functions.list", h.adminFunctionsList)
	mux.HandleFunc("POST /api/admin.functions.list", h.adminFunctionsList)
	mux.HandleFunc("GET /api/admin.workflows.search", h.adminWorkflowsSearch)
	mux.HandleFunc("POST /api/admin.workflows.search", h.adminWorkflowsSearch)
	mux.HandleFunc("GET /api/admin.workflows.unpublish", h.adminWorkflowsUnpublish)
	mux.HandleFunc("POST /api/admin.workflows.unpublish", h.adminWorkflowsUnpublish)
	mux.HandleFunc("GET /api/admin.workflows.collaborators.add", h.adminWorkflowsCollaboratorsAdd)
	mux.HandleFunc("POST /api/admin.workflows.collaborators.add", h.adminWorkflowsCollaboratorsAdd)
	mux.HandleFunc("GET /api/admin.workflows.collaborators.remove", h.adminWorkflowsCollaboratorsRemove)
	mux.HandleFunc("POST /api/admin.workflows.collaborators.remove", h.adminWorkflowsCollaboratorsRemove)
	mux.HandleFunc("GET /api/admin.users.session.list", h.adminUsersSessionList)
	mux.HandleFunc("POST /api/admin.users.session.list", h.adminUsersSessionList)
	mux.HandleFunc("GET /api/admin.users.session.resetBulk", h.adminUsersSessionResetBulk)
	mux.HandleFunc("POST /api/admin.users.session.resetBulk", h.adminUsersSessionResetBulk)
	mux.HandleFunc("GET /api/admin.users.setAdmin", h.adminUsersSetAdmin)
	mux.HandleFunc("POST /api/admin.users.setAdmin", h.adminUsersSetAdmin)
	mux.HandleFunc("GET /api/admin.users.setOwner", h.adminUsersSetOwner)
	mux.HandleFunc("POST /api/admin.users.setOwner", h.adminUsersSetOwner)
	mux.HandleFunc("GET /api/admin.users.setRegular", h.adminUsersSetRegular)
	mux.HandleFunc("POST /api/admin.users.setRegular", h.adminUsersSetRegular)
	mux.HandleFunc("GET /api/admin.users.setExpiration", h.adminUsersSetExpiration)
	mux.HandleFunc("POST /api/admin.users.setExpiration", h.adminUsersSetExpiration)
	mux.HandleFunc("GET /api/apps.icon.set", h.appsIconSet)
	mux.HandleFunc("POST /api/apps.icon.set", h.appsIconSet)
	mux.HandleFunc("GET /api/apps.auth.external.get", h.appsAuthExternalGet)
	mux.HandleFunc("POST /api/apps.auth.external.get", h.appsAuthExternalGet)
	mux.HandleFunc("GET /api/apps.auth.external.delete", h.appsAuthExternalDelete)
	mux.HandleFunc("POST /api/apps.auth.external.delete", h.appsAuthExternalDelete)
	mux.HandleFunc("GET /api/apps.user.connection.update", h.appsUserConnectionUpdate)
	mux.HandleFunc("POST /api/apps.user.connection.update", h.appsUserConnectionUpdate)
	mux.HandleFunc("GET /api/apps.user.connection.bulkUpdate", h.appsUserConnectionBulkUpdate)
	mux.HandleFunc("POST /api/apps.user.connection.bulkUpdate", h.appsUserConnectionBulkUpdate)
	mux.HandleFunc("GET /api/assistant.search.info", h.assistantSearchInfo)
	mux.HandleFunc("POST /api/assistant.search.info", h.assistantSearchInfo)
	mux.HandleFunc("GET /api/assistant.search.context", h.assistantSearchContext)
	mux.HandleFunc("POST /api/assistant.search.context", h.assistantSearchContext)
	mux.HandleFunc("GET /api/admin.audit.anomaly.allow.getItem", h.adminAuditAnomalyAllowGetItem)
	mux.HandleFunc("POST /api/admin.audit.anomaly.allow.getItem", h.adminAuditAnomalyAllowGetItem)
	mux.HandleFunc("GET /api/admin.audit.anomaly.allow.updateItem", h.adminAuditAnomalyAllowUpdateItem)
	mux.HandleFunc("POST /api/admin.audit.anomaly.allow.updateItem", h.adminAuditAnomalyAllowUpdateItem)
	mux.HandleFunc("GET /api/team.billing.info", h.teamBillingInfo)
	mux.HandleFunc("POST /api/team.billing.info", h.teamBillingInfo)
	mux.HandleFunc("GET /api/admin.users.unsupportedVersions.export", h.adminUsersUnsupportedVersionsExport)
	mux.HandleFunc("POST /api/admin.users.unsupportedVersions.export", h.adminUsersUnsupportedVersionsExport)
	mux.HandleFunc("GET /api/functions.workflows.steps.responses.export", h.functionsWorkflowsStepsResponsesExport)
	mux.HandleFunc("POST /api/functions.workflows.steps.responses.export", h.functionsWorkflowsStepsResponsesExport)
	mux.HandleFunc("GET /api/admin.analytics.getFile", h.adminAnalyticsGetFile)
	mux.HandleFunc("POST /api/admin.analytics.getFile", h.adminAnalyticsGetFile)
	mux.HandleFunc("GET /api/admin.analytics.messages.activity", h.adminAnalyticsMessagesActivity)
	mux.HandleFunc("POST /api/admin.analytics.messages.activity", h.adminAnalyticsMessagesActivity)
	mux.HandleFunc("GET /api/admin.analytics.messages.metadata", h.adminAnalyticsMessagesMetadata)
	mux.HandleFunc("POST /api/admin.analytics.messages.metadata", h.adminAnalyticsMessagesMetadata)
	mux.HandleFunc("GET /api/apps.activities.list", h.appsActivitiesList)
	mux.HandleFunc("POST /api/apps.activities.list", h.appsActivitiesList)
	mux.HandleFunc("GET /api/admin.apps.activities.list", h.adminAppsActivitiesList)
	mux.HandleFunc("POST /api/admin.apps.activities.list", h.adminAppsActivitiesList)
	mux.HandleFunc("GET /api/admin.conversations.lookup", h.adminConversationsLookup)
	mux.HandleFunc("POST /api/admin.conversations.lookup", h.adminConversationsLookup)
	mux.HandleFunc("GET /api/admin.conversations.bulkMove", h.adminConversationsBulkMove)
	mux.HandleFunc("POST /api/admin.conversations.bulkMove", h.adminConversationsBulkMove)
	mux.HandleFunc("GET /api/admin.conversations.bulkSetExcludeFromSlackAi", h.adminConversationsBulkSetExcludeFromAI)
	mux.HandleFunc("POST /api/admin.conversations.bulkSetExcludeFromSlackAi", h.adminConversationsBulkSetExcludeFromAI)
	mux.HandleFunc("GET /api/admin.conversations.bulkSetProperties", h.adminConversationsBulkSetProperties)
	mux.HandleFunc("POST /api/admin.conversations.bulkSetProperties", h.adminConversationsBulkSetProperties)
	mux.HandleFunc("GET /api/admin.conversations.linkObjects", h.adminConversationsLinkObjects)
	mux.HandleFunc("POST /api/admin.conversations.linkObjects", h.adminConversationsLinkObjects)
	mux.HandleFunc("GET /api/admin.conversations.unlinkObjects", h.adminConversationsUnlinkObjects)
	mux.HandleFunc("POST /api/admin.conversations.unlinkObjects", h.adminConversationsUnlinkObjects)
	mux.HandleFunc("GET /api/admin.conversations.createForObjects", h.adminConversationsCreateForObjects)
	mux.HandleFunc("POST /api/admin.conversations.createForObjects", h.adminConversationsCreateForObjects)
	mux.HandleFunc("GET /api/admin.apps.config.lookup", h.adminAppsConfigLookup)
	mux.HandleFunc("POST /api/admin.apps.config.lookup", h.adminAppsConfigLookup)
	mux.HandleFunc("GET /api/admin.apps.config.set", h.adminAppsConfigSet)
	mux.HandleFunc("POST /api/admin.apps.config.set", h.adminAppsConfigSet)
	mux.HandleFunc("GET /api/admin.apps.clearResolution", h.adminAppsClearResolution)
	mux.HandleFunc("POST /api/admin.apps.clearResolution", h.adminAppsClearResolution)
	mux.HandleFunc("GET /api/admin.functions.permissions.lookup", h.adminFunctionsPermissionsLookup)
	mux.HandleFunc("POST /api/admin.functions.permissions.lookup", h.adminFunctionsPermissionsLookup)
	mux.HandleFunc("GET /api/admin.functions.permissions.set", h.adminFunctionsPermissionsSet)
	mux.HandleFunc("POST /api/admin.functions.permissions.set", h.adminFunctionsPermissionsSet)
	mux.HandleFunc("GET /api/admin.workflows.permissions.lookup", h.adminWorkflowsPermissionsLookup)
	mux.HandleFunc("POST /api/admin.workflows.permissions.lookup", h.adminWorkflowsPermissionsLookup)
	mux.HandleFunc("GET /api/admin.workflows.triggers.types.permissions.lookup", h.adminWorkflowsTriggerTypePermissionsLookup)
	mux.HandleFunc("POST /api/admin.workflows.triggers.types.permissions.lookup", h.adminWorkflowsTriggerTypePermissionsLookup)
	mux.HandleFunc("GET /api/admin.workflows.triggers.types.permissions.set", h.adminWorkflowsTriggerTypePermissionsSet)
	mux.HandleFunc("POST /api/admin.workflows.triggers.types.permissions.set", h.adminWorkflowsTriggerTypePermissionsSet)
	mux.HandleFunc("GET /api/admin.barriers.create", h.adminBarriersCreate)
	mux.HandleFunc("POST /api/admin.barriers.create", h.adminBarriersCreate)
	mux.HandleFunc("GET /api/admin.barriers.update", h.adminBarriersUpdate)
	mux.HandleFunc("POST /api/admin.barriers.update", h.adminBarriersUpdate)
	mux.HandleFunc("GET /api/admin.barriers.delete", h.adminBarriersDelete)
	mux.HandleFunc("POST /api/admin.barriers.delete", h.adminBarriersDelete)
	mux.HandleFunc("GET /api/admin.barriers.list", h.adminBarriersList)
	mux.HandleFunc("POST /api/admin.barriers.list", h.adminBarriersList)
	mux.HandleFunc("GET /api/admin.users.session.setSettings", h.adminUsersSessionSetSettings)
	mux.HandleFunc("POST /api/admin.users.session.setSettings", h.adminUsersSessionSetSettings)
	mux.HandleFunc("GET /api/admin.users.session.clearSettings", h.adminUsersSessionClearSettings)
	mux.HandleFunc("POST /api/admin.users.session.clearSettings", h.adminUsersSessionClearSettings)
	mux.HandleFunc("GET /api/admin.users.session.getSettings", h.adminUsersSessionGetSettings)
	mux.HandleFunc("POST /api/admin.users.session.getSettings", h.adminUsersSessionGetSettings)
	mux.HandleFunc("GET /api/admin.auth.policy.assignEntities", h.adminAuthPolicyAssignEntities)
	mux.HandleFunc("POST /api/admin.auth.policy.assignEntities", h.adminAuthPolicyAssignEntities)
	mux.HandleFunc("GET /api/admin.auth.policy.removeEntities", h.adminAuthPolicyRemoveEntities)
	mux.HandleFunc("POST /api/admin.auth.policy.removeEntities", h.adminAuthPolicyRemoveEntities)
	mux.HandleFunc("GET /api/admin.auth.policy.getEntities", h.adminAuthPolicyGetEntities)
	mux.HandleFunc("POST /api/admin.auth.policy.getEntities", h.adminAuthPolicyGetEntities)
	mux.HandleFunc("GET /api/admin.roles.addAssignments", h.adminRolesAddAssignments)
	mux.HandleFunc("POST /api/admin.roles.addAssignments", h.adminRolesAddAssignments)
	mux.HandleFunc("GET /api/admin.roles.removeAssignments", h.adminRolesRemoveAssignments)
	mux.HandleFunc("POST /api/admin.roles.removeAssignments", h.adminRolesRemoveAssignments)
	mux.HandleFunc("GET /api/admin.roles.listAssignments", h.adminRolesListAssignments)
	mux.HandleFunc("POST /api/admin.roles.listAssignments", h.adminRolesListAssignments)
	mux.HandleFunc("GET /api/admin.users.getExpiration", h.adminUsersGetExpiration)
	mux.HandleFunc("POST /api/admin.users.getExpiration", h.adminUsersGetExpiration)
	mux.HandleFunc("GET /api/admin.users.invite", h.adminUsersInvite)
	mux.HandleFunc("POST /api/admin.users.invite", h.adminUsersInvite)
	mux.HandleFunc("GET /api/admin.users.assign", h.adminUsersAssign)
	mux.HandleFunc("POST /api/admin.users.assign", h.adminUsersAssign)
	mux.HandleFunc("GET /api/admin.inviteRequests.approve", h.adminInviteRequestApprove)
	mux.HandleFunc("POST /api/admin.inviteRequests.approve", h.adminInviteRequestApprove)
	mux.HandleFunc("GET /api/admin.inviteRequests.approved.list", h.adminInviteRequestsApprovedList)
	mux.HandleFunc("POST /api/admin.inviteRequests.approved.list", h.adminInviteRequestsApprovedList)
	mux.HandleFunc("GET /api/admin.inviteRequests.denied.list", h.adminInviteRequestsDeniedList)
	mux.HandleFunc("POST /api/admin.inviteRequests.denied.list", h.adminInviteRequestsDeniedList)
	mux.HandleFunc("GET /api/admin.inviteRequests.deny", h.adminInviteRequestDeny)
	mux.HandleFunc("POST /api/admin.inviteRequests.deny", h.adminInviteRequestDeny)
	mux.HandleFunc("GET /api/admin.inviteRequests.list", h.adminInviteRequestsList)
	mux.HandleFunc("POST /api/admin.inviteRequests.list", h.adminInviteRequestsList)
	mux.HandleFunc("GET /api/admin.apps.approve", h.adminAppApprove)
	mux.HandleFunc("POST /api/admin.apps.approve", h.adminAppApprove)
	mux.HandleFunc("GET /api/admin.apps.approved.list", h.adminAppsApprovedList)
	mux.HandleFunc("POST /api/admin.apps.approved.list", h.adminAppsApprovedList)
	mux.HandleFunc("GET /api/admin.apps.requests.list", h.adminAppsRequestsList)
	mux.HandleFunc("POST /api/admin.apps.requests.list", h.adminAppsRequestsList)
	mux.HandleFunc("GET /api/admin.apps.restrict", h.adminAppRestrict)
	mux.HandleFunc("POST /api/admin.apps.restrict", h.adminAppRestrict)
	mux.HandleFunc("GET /api/admin.apps.restricted.list", h.adminAppsRestrictedList)
	mux.HandleFunc("POST /api/admin.apps.restricted.list", h.adminAppsRestrictedList)
	mux.HandleFunc("GET /api/admin.conversations.rename", h.adminConversationRename)
	mux.HandleFunc("POST /api/admin.conversations.rename", h.adminConversationRename)
	mux.HandleFunc("GET /api/admin.conversations.create", h.adminConversationCreate)
	mux.HandleFunc("POST /api/admin.conversations.create", h.adminConversationCreate)
	mux.HandleFunc("GET /api/admin.conversations.archive", h.adminConversationArchive)
	mux.HandleFunc("POST /api/admin.conversations.archive", h.adminConversationArchive)
	mux.HandleFunc("GET /api/admin.conversations.unarchive", h.adminConversationUnarchive)
	mux.HandleFunc("POST /api/admin.conversations.unarchive", h.adminConversationUnarchive)
	mux.HandleFunc("GET /api/admin.conversations.delete", h.adminConversationDelete)
	mux.HandleFunc("POST /api/admin.conversations.delete", h.adminConversationDelete)
	mux.HandleFunc("GET /api/admin.conversations.restrictAccess.addGroup", h.adminConversationAccessGroupAdd)
	mux.HandleFunc("POST /api/admin.conversations.restrictAccess.addGroup", h.adminConversationAccessGroupAdd)
	mux.HandleFunc("GET /api/admin.conversations.restrictAccess.listGroups", h.adminConversationAccessGroupsList)
	mux.HandleFunc("POST /api/admin.conversations.restrictAccess.listGroups", h.adminConversationAccessGroupsList)
	mux.HandleFunc("GET /api/admin.conversations.restrictAccess.removeGroup", h.adminConversationAccessGroupRemove)
	mux.HandleFunc("POST /api/admin.conversations.restrictAccess.removeGroup", h.adminConversationAccessGroupRemove)
	mux.HandleFunc("GET /api/admin.conversations.invite", h.adminConversationInvite)
	mux.HandleFunc("POST /api/admin.conversations.invite", h.adminConversationInvite)
	mux.HandleFunc("GET /api/admin.conversations.convertToPrivate", h.adminConversationConvertToPrivate)
	mux.HandleFunc("POST /api/admin.conversations.convertToPrivate", h.adminConversationConvertToPrivate)
	mux.HandleFunc("GET /api/admin.conversations.convertToPublic", h.adminConversationConvertToPublic)
	mux.HandleFunc("POST /api/admin.conversations.convertToPublic", h.adminConversationConvertToPublic)
	mux.HandleFunc("GET /api/admin.conversations.bulkArchive", h.adminConversationBulkArchive)
	mux.HandleFunc("POST /api/admin.conversations.bulkArchive", h.adminConversationBulkArchive)
	mux.HandleFunc("GET /api/admin.conversations.bulkDelete", h.adminConversationBulkDelete)
	mux.HandleFunc("POST /api/admin.conversations.bulkDelete", h.adminConversationBulkDelete)
	mux.HandleFunc("GET /api/admin.conversations.getConversationPrefs", h.adminConversationGetPrefs)
	mux.HandleFunc("POST /api/admin.conversations.getConversationPrefs", h.adminConversationGetPrefs)
	mux.HandleFunc("GET /api/admin.conversations.setConversationPrefs", h.adminConversationSetPrefs)
	mux.HandleFunc("POST /api/admin.conversations.setConversationPrefs", h.adminConversationSetPrefs)
	mux.HandleFunc("GET /api/admin.conversations.search", h.adminConversationSearch)
	mux.HandleFunc("POST /api/admin.conversations.search", h.adminConversationSearch)
	mux.HandleFunc("GET /api/admin.conversations.getTeams", h.adminConversationGetTeams)
	mux.HandleFunc("POST /api/admin.conversations.getTeams", h.adminConversationGetTeams)
	mux.HandleFunc("GET /api/admin.conversations.setTeams", h.adminConversationSetTeams)
	mux.HandleFunc("POST /api/admin.conversations.setTeams", h.adminConversationSetTeams)
	mux.HandleFunc("GET /api/admin.conversations.disconnectShared", h.adminConversationDisconnectShared)
	mux.HandleFunc("POST /api/admin.conversations.disconnectShared", h.adminConversationDisconnectShared)
	mux.HandleFunc("GET /api/admin.conversations.getCustomRetention", h.adminConversationGetCustomRetention)
	mux.HandleFunc("POST /api/admin.conversations.getCustomRetention", h.adminConversationGetCustomRetention)
	mux.HandleFunc("GET /api/admin.conversations.setCustomRetention", h.adminConversationSetCustomRetention)
	mux.HandleFunc("POST /api/admin.conversations.setCustomRetention", h.adminConversationSetCustomRetention)
	mux.HandleFunc("GET /api/admin.conversations.removeCustomRetention", h.adminConversationRemoveCustomRetention)
	mux.HandleFunc("POST /api/admin.conversations.removeCustomRetention", h.adminConversationRemoveCustomRetention)
	mux.HandleFunc("GET /api/conversations.inviteShared", h.conversationInviteShared)
	mux.HandleFunc("POST /api/conversations.inviteShared", h.conversationInviteShared)
	mux.HandleFunc("GET /api/conversations.acceptSharedInvite", h.conversationAcceptSharedInvite)
	mux.HandleFunc("POST /api/conversations.acceptSharedInvite", h.conversationAcceptSharedInvite)
	mux.HandleFunc("GET /api/conversations.approveSharedInvite", h.conversationApproveSharedInvite)
	mux.HandleFunc("POST /api/conversations.approveSharedInvite", h.conversationApproveSharedInvite)
	mux.HandleFunc("GET /api/conversations.declineSharedInvite", h.conversationDeclineSharedInvite)
	mux.HandleFunc("POST /api/conversations.declineSharedInvite", h.conversationDeclineSharedInvite)
	mux.HandleFunc("GET /api/conversations.requestSharedInvite.approve", h.conversationRequestSharedInviteApprove)
	mux.HandleFunc("POST /api/conversations.requestSharedInvite.approve", h.conversationRequestSharedInviteApprove)
	mux.HandleFunc("GET /api/conversations.requestSharedInvite.deny", h.conversationRequestSharedInviteDeny)
	mux.HandleFunc("POST /api/conversations.requestSharedInvite.deny", h.conversationRequestSharedInviteDeny)
	mux.HandleFunc("GET /api/conversations.requestSharedInvite.list", h.conversationRequestSharedInviteList)
	mux.HandleFunc("POST /api/conversations.requestSharedInvite.list", h.conversationRequestSharedInviteList)
	mux.HandleFunc("GET /api/conversations.listConnectInvites", h.conversationListConnectInvites)
	mux.HandleFunc("POST /api/conversations.listConnectInvites", h.conversationListConnectInvites)
	mux.HandleFunc("GET /api/conversations.externalInvitePermissions.set", h.conversationExternalInvitePermissionsSet)
	mux.HandleFunc("POST /api/conversations.externalInvitePermissions.set", h.conversationExternalInvitePermissionsSet)
	mux.HandleFunc("GET /api/admin.conversations.ekm.listOriginalConnectedChannelInfo", h.adminConnectedChannelInfo)
	mux.HandleFunc("POST /api/admin.conversations.ekm.listOriginalConnectedChannelInfo", h.adminConnectedChannelInfo)
	mux.HandleFunc("GET /api/admin.emoji.add", h.adminEmojiAdd)
	mux.HandleFunc("POST /api/admin.emoji.add", h.adminEmojiAdd)
	mux.HandleFunc("GET /api/admin.emoji.addAlias", h.adminEmojiAddAlias)
	mux.HandleFunc("POST /api/admin.emoji.addAlias", h.adminEmojiAddAlias)
	mux.HandleFunc("GET /api/admin.emoji.list", h.adminEmojiList)
	mux.HandleFunc("POST /api/admin.emoji.list", h.adminEmojiList)
	mux.HandleFunc("GET /api/admin.emoji.remove", h.adminEmojiRemove)
	mux.HandleFunc("POST /api/admin.emoji.remove", h.adminEmojiRemove)
	mux.HandleFunc("GET /api/admin.emoji.rename", h.adminEmojiRename)
	mux.HandleFunc("POST /api/admin.emoji.rename", h.adminEmojiRename)
	mux.HandleFunc("GET /api/emoji.list", h.emojiList)
	mux.HandleFunc("POST /api/emoji.list", h.emojiList)
	mux.HandleFunc("GET /api/chat.postMessage", h.postMessage)
	mux.HandleFunc("POST /api/chat.postMessage", h.postMessage)
	mux.HandleFunc("GET /api/chat.startStream", h.startMessageStream)
	mux.HandleFunc("POST /api/chat.startStream", h.startMessageStream)
	mux.HandleFunc("GET /api/chat.appendStream", h.appendMessageStream)
	mux.HandleFunc("POST /api/chat.appendStream", h.appendMessageStream)
	mux.HandleFunc("GET /api/chat.stopStream", h.stopMessageStream)
	mux.HandleFunc("POST /api/chat.stopStream", h.stopMessageStream)
	mux.HandleFunc("GET /api/chat.unfurl", h.chatUnfurl)
	mux.HandleFunc("POST /api/chat.unfurl", h.chatUnfurl)
	mux.HandleFunc("GET /api/chat.postEphemeral", h.postEphemeral)
	mux.HandleFunc("POST /api/chat.postEphemeral", h.postEphemeral)
	mux.HandleFunc("GET /api/chat.meMessage", h.meMessage)
	mux.HandleFunc("POST /api/chat.meMessage", h.meMessage)
	mux.HandleFunc("GET /api/chat.update", h.updateMessage)
	mux.HandleFunc("POST /api/chat.update", h.updateMessage)
	mux.HandleFunc("GET /api/chat.delete", h.deleteMessage)
	mux.HandleFunc("POST /api/chat.delete", h.deleteMessage)
	mux.HandleFunc("GET /api/chat.getPermalink", h.getPermalink)
	mux.HandleFunc("POST /api/chat.getPermalink", h.getPermalink)
	mux.HandleFunc("GET /api/chat.scheduleMessage", h.scheduleMessage)
	mux.HandleFunc("POST /api/chat.scheduleMessage", h.scheduleMessage)
	mux.HandleFunc("GET /api/chat.scheduledMessages.list", h.scheduledMessagesList)
	mux.HandleFunc("POST /api/chat.scheduledMessages.list", h.scheduledMessagesList)
	mux.HandleFunc("GET /api/chat.deleteScheduledMessage", h.deleteScheduledMessage)
	mux.HandleFunc("POST /api/chat.deleteScheduledMessage", h.deleteScheduledMessage)
	mux.HandleFunc("GET /api/conversations.history", h.history)
	mux.HandleFunc("POST /api/conversations.history", h.history)
	mux.HandleFunc("GET /api/conversations.replies", h.replies)
	mux.HandleFunc("POST /api/conversations.replies", h.replies)
	mux.HandleFunc("GET /api/conversations.info", h.conversationInfo)
	mux.HandleFunc("POST /api/conversations.info", h.conversationInfo)
	mux.HandleFunc("GET /api/users.info", h.userInfo)
	mux.HandleFunc("POST /api/users.info", h.userInfo)
	mux.HandleFunc("GET /api/users.identity", h.usersIdentity)
	mux.HandleFunc("POST /api/users.identity", h.usersIdentity)
	mux.HandleFunc("GET /api/users.lookupByEmail", h.lookupUserByEmail)
	mux.HandleFunc("POST /api/users.lookupByEmail", h.lookupUserByEmail)
	mux.HandleFunc("GET /api/users.getPresence", h.getPresence)
	mux.HandleFunc("POST /api/users.getPresence", h.getPresence)
	mux.HandleFunc("GET /api/users.setPresence", h.setPresence)
	mux.HandleFunc("POST /api/users.setPresence", h.setPresence)
	mux.HandleFunc("GET /api/dnd.info", h.dndInfo)
	mux.HandleFunc("POST /api/dnd.info", h.dndInfo)
	mux.HandleFunc("GET /api/dnd.endDnd", h.dndEnd)
	mux.HandleFunc("POST /api/dnd.endDnd", h.dndEnd)
	mux.HandleFunc("GET /api/dnd.endSnooze", h.dndEndSnooze)
	mux.HandleFunc("POST /api/dnd.endSnooze", h.dndEndSnooze)
	mux.HandleFunc("GET /api/dnd.setSnooze", h.dndSetSnooze)
	mux.HandleFunc("POST /api/dnd.setSnooze", h.dndSetSnooze)
	mux.HandleFunc("GET /api/dnd.teamInfo", h.dndTeamInfo)
	mux.HandleFunc("POST /api/dnd.teamInfo", h.dndTeamInfo)
	mux.HandleFunc("GET /api/users.profile.get", h.getUserProfile)
	mux.HandleFunc("POST /api/users.profile.get", h.getUserProfile)
	mux.HandleFunc("GET /api/users.list", h.usersList)
	mux.HandleFunc("POST /api/users.list", h.usersList)
	mux.HandleFunc("GET /api/users.profile.set", h.setUserProfile)
	mux.HandleFunc("POST /api/users.profile.set", h.setUserProfile)
	mux.HandleFunc("GET /api/users.deletePhoto", h.deleteUserPhoto)
	mux.HandleFunc("POST /api/users.deletePhoto", h.deleteUserPhoto)
	mux.HandleFunc("GET /api/users.setPhoto", h.setUserPhoto)
	mux.HandleFunc("POST /api/users.setPhoto", h.setUserPhoto)
	mux.HandleFunc("GET /api/users.setActive", h.usersSetActive)
	mux.HandleFunc("POST /api/users.setActive", h.usersSetActive)
	mux.HandleFunc("GET /api/conversations.list", h.conversationsList)
	mux.HandleFunc("POST /api/conversations.list", h.conversationsList)
	mux.HandleFunc("GET /api/users.conversations", h.usersConversations)
	mux.HandleFunc("POST /api/users.conversations", h.usersConversations)
	mux.HandleFunc("GET /api/conversations.members", h.conversationMembers)
	mux.HandleFunc("POST /api/conversations.members", h.conversationMembers)
	mux.HandleFunc("GET /api/conversations.create", h.createConversation)
	mux.HandleFunc("POST /api/conversations.create", h.createConversation)
	mux.HandleFunc("GET /api/conversations.join", h.joinConversation)
	mux.HandleFunc("POST /api/conversations.join", h.joinConversation)
	mux.HandleFunc("GET /api/conversations.invite", h.inviteConversation)
	mux.HandleFunc("POST /api/conversations.invite", h.inviteConversation)
	mux.HandleFunc("GET /api/conversations.leave", h.leaveConversation)
	mux.HandleFunc("POST /api/conversations.leave", h.leaveConversation)
	mux.HandleFunc("GET /api/conversations.kick", h.kickConversation)
	mux.HandleFunc("POST /api/conversations.kick", h.kickConversation)
	mux.HandleFunc("GET /api/conversations.rename", h.renameConversation)
	mux.HandleFunc("POST /api/conversations.rename", h.renameConversation)
	mux.HandleFunc("GET /api/conversations.setTopic", h.setConversationTopic)
	mux.HandleFunc("POST /api/conversations.setTopic", h.setConversationTopic)
	mux.HandleFunc("GET /api/conversations.setPurpose", h.setConversationPurpose)
	mux.HandleFunc("POST /api/conversations.setPurpose", h.setConversationPurpose)
	mux.HandleFunc("GET /api/conversations.archive", h.archiveConversation)
	mux.HandleFunc("POST /api/conversations.archive", h.archiveConversation)
	mux.HandleFunc("GET /api/conversations.unarchive", h.unarchiveConversation)
	mux.HandleFunc("POST /api/conversations.unarchive", h.unarchiveConversation)
	mux.HandleFunc("GET /api/conversations.close", h.closeConversation)
	mux.HandleFunc("POST /api/conversations.close", h.closeConversation)
	mux.HandleFunc("GET /api/conversations.open", h.openConversation)
	mux.HandleFunc("POST /api/conversations.open", h.openConversation)
	mux.HandleFunc("GET /api/conversations.mark", h.markConversation)
	mux.HandleFunc("POST /api/conversations.mark", h.markConversation)
	mux.HandleFunc("GET /api/reactions.add", h.addReaction)
	mux.HandleFunc("POST /api/reactions.add", h.addReaction)
	mux.HandleFunc("GET /api/reactions.remove", h.removeReaction)
	mux.HandleFunc("POST /api/reactions.remove", h.removeReaction)
	mux.HandleFunc("GET /api/reactions.get", h.getReactions)
	mux.HandleFunc("POST /api/reactions.get", h.getReactions)
	mux.HandleFunc("GET /api/reactions.list", h.listUserReactions)
	mux.HandleFunc("POST /api/reactions.list", h.listUserReactions)
	mux.HandleFunc("GET /api/assistant.threads.setTitle", h.setAssistantThreadTitle)
	mux.HandleFunc("POST /api/assistant.threads.setTitle", h.setAssistantThreadTitle)
	mux.HandleFunc("GET /api/assistant.threads.setStatus", h.setAssistantThreadStatus)
	mux.HandleFunc("POST /api/assistant.threads.setStatus", h.setAssistantThreadStatus)
	mux.HandleFunc("GET /api/assistant.threads.setSuggestedPrompts", h.setAssistantThreadSuggestedPrompts)
	mux.HandleFunc("POST /api/assistant.threads.setSuggestedPrompts", h.setAssistantThreadSuggestedPrompts)
	mux.HandleFunc("GET /api/agents.sessions.setStatus", h.setAgentSessionStatus)
	mux.HandleFunc("POST /api/agents.sessions.setStatus", h.setAgentSessionStatus)
	mux.HandleFunc("GET /api/agents.sessions.rename", h.renameAgentSession)
	mux.HandleFunc("POST /api/agents.sessions.rename", h.renameAgentSession)
	mux.HandleFunc("GET /api/agents.conversations.create", h.createCodeChannel)
	mux.HandleFunc("POST /api/agents.conversations.create", h.createCodeChannel)
	mux.HandleFunc("GET /api/agents.conversations.archive", h.archiveCodeChannel)
	mux.HandleFunc("POST /api/agents.conversations.archive", h.archiveCodeChannel)
	mux.HandleFunc("GET /api/agents.conversations.setProperties", h.setCodeChannelProperties)
	mux.HandleFunc("POST /api/agents.conversations.setProperties", h.setCodeChannelProperties)
	mux.HandleFunc("GET /api/agents.conversations.setView", h.setCodeChannelView)
	mux.HandleFunc("POST /api/agents.conversations.setView", h.setCodeChannelView)
	mux.HandleFunc("GET /api/agents.conversations.listViews", h.listCodeChannelViews)
	mux.HandleFunc("POST /api/agents.conversations.listViews", h.listCodeChannelViews)
	mux.HandleFunc("GET /api/agents.conversations.removeView", h.removeCodeChannelView)
	mux.HandleFunc("POST /api/agents.conversations.removeView", h.removeCodeChannelView)
	mux.HandleFunc("GET /api/agents.conversations.setCommands", h.setCodeChannelCommands)
	mux.HandleFunc("POST /api/agents.conversations.setCommands", h.setCodeChannelCommands)
	mux.HandleFunc("GET /api/agents.conversations.getCanvas", h.getCodeChannelCanvas)
	mux.HandleFunc("POST /api/agents.conversations.getCanvas", h.getCodeChannelCanvas)
	mux.HandleFunc("GET /api/agents.conversations.setCanvasContent", h.setCodeChannelCanvasContent)
	mux.HandleFunc("POST /api/agents.conversations.setCanvasContent", h.setCodeChannelCanvasContent)
	mux.HandleFunc("GET /api/pins.add", h.addPin)
	mux.HandleFunc("POST /api/pins.add", h.addPin)
	mux.HandleFunc("GET /api/pins.remove", h.removePin)
	mux.HandleFunc("POST /api/pins.remove", h.removePin)
	mux.HandleFunc("GET /api/pins.list", h.listPins)
	mux.HandleFunc("POST /api/pins.list", h.listPins)
	mux.HandleFunc("GET /api/stars.add", h.addStar)
	mux.HandleFunc("POST /api/stars.add", h.addStar)
	mux.HandleFunc("GET /api/stars.list", h.listStars)
	mux.HandleFunc("POST /api/stars.list", h.listStars)
	mux.HandleFunc("GET /api/stars.remove", h.removeStar)
	mux.HandleFunc("POST /api/stars.remove", h.removeStar)
	mux.HandleFunc("GET /api/bookmarks.add", h.addBookmark)
	mux.HandleFunc("POST /api/bookmarks.add", h.addBookmark)
	mux.HandleFunc("GET /api/bookmarks.edit", h.editBookmark)
	mux.HandleFunc("POST /api/bookmarks.edit", h.editBookmark)
	mux.HandleFunc("GET /api/bookmarks.list", h.listBookmarks)
	mux.HandleFunc("POST /api/bookmarks.list", h.listBookmarks)
	mux.HandleFunc("GET /api/bookmarks.remove", h.removeBookmark)
	mux.HandleFunc("POST /api/bookmarks.remove", h.removeBookmark)
	mux.HandleFunc("GET /api/canvases.create", h.createCanvas)
	mux.HandleFunc("POST /api/canvases.create", h.createCanvas)
	mux.HandleFunc("GET /api/canvases.edit", h.editCanvas)
	mux.HandleFunc("POST /api/canvases.edit", h.editCanvas)
	mux.HandleFunc("GET /api/canvases.delete", h.deleteCanvas)
	mux.HandleFunc("POST /api/canvases.delete", h.deleteCanvas)
	mux.HandleFunc("GET /api/canvases.access.set", h.setCanvasAccess)
	mux.HandleFunc("POST /api/canvases.access.set", h.setCanvasAccess)
	mux.HandleFunc("GET /api/canvases.access.delete", h.deleteCanvasAccess)
	mux.HandleFunc("POST /api/canvases.access.delete", h.deleteCanvasAccess)
	mux.HandleFunc("GET /api/canvases.sections.lookup", h.lookupCanvasSections)
	mux.HandleFunc("POST /api/canvases.sections.lookup", h.lookupCanvasSections)
	mux.HandleFunc("GET /api/canvases.getContent", h.getCanvasContent)
	mux.HandleFunc("POST /api/canvases.getContent", h.getCanvasContent)
	mux.HandleFunc("GET /api/conversations.canvases.create", h.createConversationCanvas)
	mux.HandleFunc("POST /api/conversations.canvases.create", h.createConversationCanvas)
	mux.HandleFunc("GET /api/slackLists.create", h.createList)
	mux.HandleFunc("POST /api/slackLists.create", h.createList)
	mux.HandleFunc("GET /api/slackLists.update", h.updateList)
	mux.HandleFunc("POST /api/slackLists.update", h.updateList)
	mux.HandleFunc("GET /api/slackLists.items.create", h.createListItem)
	mux.HandleFunc("POST /api/slackLists.items.create", h.createListItem)
	mux.HandleFunc("GET /api/slackLists.items.info", h.listItemInfo)
	mux.HandleFunc("POST /api/slackLists.items.info", h.listItemInfo)
	mux.HandleFunc("GET /api/slackLists.items.list", h.listItems)
	mux.HandleFunc("POST /api/slackLists.items.list", h.listItems)
	mux.HandleFunc("GET /api/slackLists.items.update", h.updateListItem)
	mux.HandleFunc("POST /api/slackLists.items.update", h.updateListItem)
	mux.HandleFunc("GET /api/slackLists.items.delete", h.deleteListItem)
	mux.HandleFunc("POST /api/slackLists.items.delete", h.deleteListItem)
	mux.HandleFunc("GET /api/slackLists.items.deleteMultiple", h.deleteListItems)
	mux.HandleFunc("POST /api/slackLists.items.deleteMultiple", h.deleteListItems)
	mux.HandleFunc("GET /api/slackLists.access.set", h.setListAccess)
	mux.HandleFunc("POST /api/slackLists.access.set", h.setListAccess)
	mux.HandleFunc("GET /api/slackLists.access.delete", h.deleteListAccess)
	mux.HandleFunc("POST /api/slackLists.access.delete", h.deleteListAccess)
	mux.HandleFunc("GET /api/slackLists.download.start", h.startListDownload)
	mux.HandleFunc("POST /api/slackLists.download.start", h.startListDownload)
	mux.HandleFunc("GET /api/slackLists.download.get", h.getListDownload)
	mux.HandleFunc("POST /api/slackLists.download.get", h.getListDownload)
	mux.HandleFunc("GET /api/entity.presentDetails", h.presentEntityDetails)
	mux.HandleFunc("POST /api/entity.presentDetails", h.presentEntityDetails)
	mux.HandleFunc("GET /api/entity.presentComments", h.presentEntityComments)
	mux.HandleFunc("POST /api/entity.presentComments", h.presentEntityComments)
	mux.HandleFunc("GET /api/entity.acknowledgeCommentAction", h.acknowledgeEntityCommentAction)
	mux.HandleFunc("POST /api/entity.acknowledgeCommentAction", h.acknowledgeEntityCommentAction)
	mux.HandleFunc("GET /api/reminders.add", h.addReminder)
	mux.HandleFunc("POST /api/reminders.add", h.addReminder)
	mux.HandleFunc("GET /api/reminders.complete", h.completeReminder)
	mux.HandleFunc("POST /api/reminders.complete", h.completeReminder)
	mux.HandleFunc("GET /api/reminders.delete", h.deleteReminder)
	mux.HandleFunc("POST /api/reminders.delete", h.deleteReminder)
	mux.HandleFunc("GET /api/reminders.info", h.reminderInfo)
	mux.HandleFunc("POST /api/reminders.info", h.reminderInfo)
	mux.HandleFunc("GET /api/todos.create", h.todosCreate)
	mux.HandleFunc("POST /api/todos.create", h.todosCreate)
	mux.HandleFunc("GET /api/todos.list", h.todosList)
	mux.HandleFunc("POST /api/todos.list", h.todosList)
	mux.HandleFunc("GET /api/todos.update", h.todosUpdate)
	mux.HandleFunc("POST /api/todos.update", h.todosUpdate)
	mux.HandleFunc("GET /api/admin.analytics.members.activity", h.analyticsMembersActivity)
	mux.HandleFunc("POST /api/admin.analytics.members.activity", h.analyticsMembersActivity)
	mux.HandleFunc("GET /api/admin.analytics.members.metadata", h.analyticsMembersMetadata)
	mux.HandleFunc("POST /api/admin.analytics.members.metadata", h.analyticsMembersMetadata)
	mux.HandleFunc("GET /api/admin.analytics.channels.activity", h.analyticsChannelsActivity)
	mux.HandleFunc("POST /api/admin.analytics.channels.activity", h.analyticsChannelsActivity)
	mux.HandleFunc("GET /api/admin.analytics.channels.metadata", h.analyticsChannelsMetadata)
	mux.HandleFunc("POST /api/admin.analytics.channels.metadata", h.analyticsChannelsMetadata)
	mux.HandleFunc("GET /api/admin.conversations.kick", h.adminConversationKick)
	mux.HandleFunc("POST /api/admin.conversations.kick", h.adminConversationKick)
	mux.HandleFunc("GET /api/admin.users.deactivate", h.adminUsersDeactivate)
	mux.HandleFunc("POST /api/admin.users.deactivate", h.adminUsersDeactivate)
	mux.HandleFunc("GET /api/apps.collaborators.add", h.addAppCollaborator)
	mux.HandleFunc("POST /api/apps.collaborators.add", h.addAppCollaborator)
	mux.HandleFunc("GET /api/apps.collaborators.list", h.listAppCollaborators)
	mux.HandleFunc("POST /api/apps.collaborators.list", h.listAppCollaborators)
	mux.HandleFunc("GET /api/apps.collaborators.remove", h.removeAppCollaborator)
	mux.HandleFunc("POST /api/apps.collaborators.remove", h.removeAppCollaborator)
	mux.HandleFunc("GET /api/apps.connectManager", h.connectManager)
	mux.HandleFunc("POST /api/apps.connectManager", h.connectManager)
	mux.HandleFunc("GET /api/apps.disconnectManager", h.disconnectManager)
	mux.HandleFunc("POST /api/apps.disconnectManager", h.disconnectManager)
	mux.HandleFunc("GET /api/apps.managedInstall", h.managedInstall)
	mux.HandleFunc("POST /api/apps.managedInstall", h.managedInstall)
	mux.HandleFunc("GET /api/admin.slackbot.skills.list", h.adminSlackbotSkillsList)
	mux.HandleFunc("POST /api/admin.slackbot.skills.list", h.adminSlackbotSkillsList)
	mux.HandleFunc("GET /api/admin.slackbot.skills.publish", h.adminSlackbotSkillsPublish)
	mux.HandleFunc("POST /api/admin.slackbot.skills.publish", h.adminSlackbotSkillsPublish)
	mux.HandleFunc("GET /api/admin.slackbot.skills.setAutoEnabled", h.adminSlackbotSkillsSetAutoEnabled)
	mux.HandleFunc("POST /api/admin.slackbot.skills.setAutoEnabled", h.adminSlackbotSkillsSetAutoEnabled)
	mux.HandleFunc("GET /api/admin.slackbot.skills.unpublish", h.adminSlackbotSkillsUnpublish)
	mux.HandleFunc("POST /api/admin.slackbot.skills.unpublish", h.adminSlackbotSkillsUnpublish)
	mux.HandleFunc("GET /api/slackbot.skills.create", h.slackbotSkillsCreate)
	mux.HandleFunc("POST /api/slackbot.skills.create", h.slackbotSkillsCreate)
	mux.HandleFunc("GET /api/slackbot.skills.delete", h.slackbotSkillsDelete)
	mux.HandleFunc("POST /api/slackbot.skills.delete", h.slackbotSkillsDelete)
	mux.HandleFunc("GET /api/slackbot.skills.info", h.slackbotSkillsInfo)
	mux.HandleFunc("POST /api/slackbot.skills.info", h.slackbotSkillsInfo)
	mux.HandleFunc("GET /api/slackbot.skills.library.add", h.slackbotSkillsLibraryAdd)
	mux.HandleFunc("POST /api/slackbot.skills.library.add", h.slackbotSkillsLibraryAdd)
	mux.HandleFunc("GET /api/slackbot.skills.library.remove", h.slackbotSkillsLibraryRemove)
	mux.HandleFunc("POST /api/slackbot.skills.library.remove", h.slackbotSkillsLibraryRemove)
	mux.HandleFunc("GET /api/slackbot.skills.list", h.slackbotSkillsList)
	mux.HandleFunc("POST /api/slackbot.skills.list", h.slackbotSkillsList)
	mux.HandleFunc("GET /api/slackbot.skills.update", h.slackbotSkillsUpdate)
	mux.HandleFunc("POST /api/slackbot.skills.update", h.slackbotSkillsUpdate)
	mux.HandleFunc("GET /api/slackbot.skillSets.create", h.slackbotSkillSetsCreate)
	mux.HandleFunc("POST /api/slackbot.skillSets.create", h.slackbotSkillSetsCreate)
	mux.HandleFunc("GET /api/slackbot.skillSets.delete", h.slackbotSkillSetsDelete)
	mux.HandleFunc("POST /api/slackbot.skillSets.delete", h.slackbotSkillSetsDelete)
	mux.HandleFunc("GET /api/slackbot.skillSets.info", h.slackbotSkillSetsInfo)
	mux.HandleFunc("POST /api/slackbot.skillSets.info", h.slackbotSkillSetsInfo)
	mux.HandleFunc("GET /api/slackbot.skillSets.items.add", h.slackbotSkillSetsItemsAdd)
	mux.HandleFunc("POST /api/slackbot.skillSets.items.add", h.slackbotSkillSetsItemsAdd)
	mux.HandleFunc("GET /api/slackbot.skillSets.items.remove", h.slackbotSkillSetsItemsRemove)
	mux.HandleFunc("POST /api/slackbot.skillSets.items.remove", h.slackbotSkillSetsItemsRemove)
	mux.HandleFunc("GET /api/slackbot.skillSets.library.add", h.slackbotSkillSetsLibraryAdd)
	mux.HandleFunc("POST /api/slackbot.skillSets.library.add", h.slackbotSkillSetsLibraryAdd)
	mux.HandleFunc("GET /api/slackbot.skillSets.library.remove", h.slackbotSkillSetsLibraryRemove)
	mux.HandleFunc("POST /api/slackbot.skillSets.library.remove", h.slackbotSkillSetsLibraryRemove)
	mux.HandleFunc("GET /api/slackbot.skillSets.list", h.slackbotSkillSetsList)
	mux.HandleFunc("POST /api/slackbot.skillSets.list", h.slackbotSkillSetsList)
	mux.HandleFunc("GET /api/slackbot.skillSets.update", h.slackbotSkillSetsUpdate)
	mux.HandleFunc("POST /api/slackbot.skillSets.update", h.slackbotSkillSetsUpdate)
	mux.HandleFunc("GET /api/apps.user.connection.requestAuth", h.requestConnectionAuth)
	mux.HandleFunc("POST /api/apps.user.connection.requestAuth", h.requestConnectionAuth)
	mux.HandleFunc("GET /api/reminders.list", h.listReminders)
	mux.HandleFunc("POST /api/reminders.list", h.listReminders)
	mux.HandleFunc("GET /api/usergroups.create", h.createUserGroup)
	mux.HandleFunc("POST /api/usergroups.create", h.createUserGroup)
	mux.HandleFunc("GET /api/usergroups.update", h.updateUserGroup)
	mux.HandleFunc("POST /api/usergroups.update", h.updateUserGroup)
	mux.HandleFunc("GET /api/usergroups.enable", h.enableUserGroup)
	mux.HandleFunc("POST /api/usergroups.enable", h.enableUserGroup)
	mux.HandleFunc("GET /api/usergroups.disable", h.disableUserGroup)
	mux.HandleFunc("POST /api/usergroups.disable", h.disableUserGroup)
	mux.HandleFunc("GET /api/usergroups.list", h.listUserGroups)
	mux.HandleFunc("POST /api/usergroups.list", h.listUserGroups)
	mux.HandleFunc("GET /api/usergroups.users.list", h.userGroupUsers)
	mux.HandleFunc("POST /api/usergroups.users.list", h.userGroupUsers)
	mux.HandleFunc("GET /api/usergroups.users.update", h.updateUserGroupUsers)
	mux.HandleFunc("POST /api/usergroups.users.update", h.updateUserGroupUsers)
	mux.HandleFunc("GET /api/admin.usergroups.addChannels", h.adminUserGroupAddChannels)
	mux.HandleFunc("POST /api/admin.usergroups.addChannels", h.adminUserGroupAddChannels)
	mux.HandleFunc("GET /api/admin.usergroups.addTeams", h.adminUserGroupAddTeams)
	mux.HandleFunc("POST /api/admin.usergroups.addTeams", h.adminUserGroupAddTeams)
	mux.HandleFunc("GET /api/admin.usergroups.removeChannels", h.adminUserGroupRemoveChannels)
	mux.HandleFunc("POST /api/admin.usergroups.removeChannels", h.adminUserGroupRemoveChannels)
	mux.HandleFunc("GET /api/admin.usergroups.listChannels", h.adminUserGroupListChannels)
	mux.HandleFunc("POST /api/admin.usergroups.listChannels", h.adminUserGroupListChannels)
	mux.HandleFunc("GET /api/admin.usergroups.addUsers", h.adminUserGroupAddUsers)
	mux.HandleFunc("POST /api/admin.usergroups.addUsers", h.adminUserGroupAddUsers)
	mux.HandleFunc("GET /api/admin.usergroups.create", h.adminUserGroupCreate)
	mux.HandleFunc("POST /api/admin.usergroups.create", h.adminUserGroupCreate)
	mux.HandleFunc("GET /api/admin.usergroups.fetch", h.adminUserGroupFetch)
	mux.HandleFunc("POST /api/admin.usergroups.fetch", h.adminUserGroupFetch)
	mux.HandleFunc("GET /api/admin.usergroups.removeTeams", h.adminUserGroupRemoveTeams)
	mux.HandleFunc("POST /api/admin.usergroups.removeTeams", h.adminUserGroupRemoveTeams)
	mux.HandleFunc("GET /api/admin.usergroups.removeUsers", h.adminUserGroupRemoveUsers)
	mux.HandleFunc("POST /api/admin.usergroups.removeUsers", h.adminUserGroupRemoveUsers)
	mux.HandleFunc("GET /api/admin.usergroups.update", h.adminUserGroupUpdate)
	mux.HandleFunc("POST /api/admin.usergroups.update", h.adminUserGroupUpdate)
	mux.HandleFunc("GET /api/admin.usergroups.uploadUsers", h.adminUserGroupUploadUsers)
	mux.HandleFunc("POST /api/admin.usergroups.uploadUsers", h.adminUserGroupUploadUsers)
	mux.HandleFunc("GET /api/admin.teams.settings.info", h.adminTeamSettingsInfo)
	mux.HandleFunc("POST /api/admin.teams.settings.info", h.adminTeamSettingsInfo)
	mux.HandleFunc("GET /api/admin.teams.settings.setName", h.adminTeamSettingsSetName)
	mux.HandleFunc("POST /api/admin.teams.settings.setName", h.adminTeamSettingsSetName)
	mux.HandleFunc("GET /api/admin.teams.settings.setDescription", h.adminTeamSettingsSetDescription)
	mux.HandleFunc("POST /api/admin.teams.settings.setDescription", h.adminTeamSettingsSetDescription)
	mux.HandleFunc("GET /api/admin.teams.settings.setDiscoverability", h.adminTeamSettingsSetDiscoverability)
	mux.HandleFunc("POST /api/admin.teams.settings.setDiscoverability", h.adminTeamSettingsSetDiscoverability)
	mux.HandleFunc("GET /api/admin.teams.settings.setIcon", h.adminTeamSettingsSetIcon)
	mux.HandleFunc("POST /api/admin.teams.settings.setIcon", h.adminTeamSettingsSetIcon)
	mux.HandleFunc("GET /api/admin.teams.settings.setDefaultChannels", h.adminTeamSettingsSetDefaultChannels)
	mux.HandleFunc("POST /api/admin.teams.settings.setDefaultChannels", h.adminTeamSettingsSetDefaultChannels)
	mux.HandleFunc("GET /api/admin.teams.list", h.adminTeamsList)
	mux.HandleFunc("POST /api/admin.teams.list", h.adminTeamsList)
	mux.HandleFunc("GET /api/admin.teams.create", h.adminTeamsCreate)
	mux.HandleFunc("POST /api/admin.teams.create", h.adminTeamsCreate)
	mux.HandleFunc("GET /api/admin.teams.admins.list", h.adminTeamsAdminsList)
	mux.HandleFunc("POST /api/admin.teams.admins.list", h.adminTeamsAdminsList)
	mux.HandleFunc("GET /api/admin.teams.owners.list", h.adminTeamsOwnersList)
	mux.HandleFunc("POST /api/admin.teams.owners.list", h.adminTeamsOwnersList)
	mux.HandleFunc("GET /api/calls.add", h.addCall)
	mux.HandleFunc("POST /api/calls.add", h.addCall)
	mux.HandleFunc("GET /api/calls.end", h.endCall)
	mux.HandleFunc("POST /api/calls.end", h.endCall)
	mux.HandleFunc("GET /api/calls.info", h.callInfo)
	mux.HandleFunc("POST /api/calls.info", h.callInfo)
	mux.HandleFunc("GET /api/calls.update", h.updateCall)
	mux.HandleFunc("POST /api/calls.update", h.updateCall)
	mux.HandleFunc("GET /api/calls.participants.add", h.addCallParticipants)
	mux.HandleFunc("POST /api/calls.participants.add", h.addCallParticipants)
	mux.HandleFunc("GET /api/calls.participants.remove", h.removeCallParticipants)
	mux.HandleFunc("POST /api/calls.participants.remove", h.removeCallParticipants)
	mux.HandleFunc("GET /api/search.messages", h.searchMessages)
	mux.HandleFunc("POST /api/search.messages", h.searchMessages)
	mux.HandleFunc("GET /api/search.files", h.searchFiles)
	mux.HandleFunc("POST /api/search.files", h.searchFiles)
	mux.HandleFunc("GET /api/search.all", h.searchAll)
	mux.HandleFunc("POST /api/search.all", h.searchAll)
	mux.HandleFunc("GET /api/files.info", h.fileInfo)
	mux.HandleFunc("POST /api/files.info", h.fileInfo)
	mux.HandleFunc("GET /api/files.delete", h.deleteFile)
	mux.HandleFunc("POST /api/files.delete", h.deleteFile)
	mux.HandleFunc("GET /api/files.comments.delete", h.deleteFileComment)
	mux.HandleFunc("POST /api/files.comments.delete", h.deleteFileComment)
	mux.HandleFunc("GET /api/files.list", h.filesList)
	mux.HandleFunc("POST /api/files.list", h.filesList)
	mux.HandleFunc("GET /api/files.upload", h.fileUpload)
	mux.HandleFunc("POST /api/files.upload", h.fileUpload)
	mux.HandleFunc("GET /api/files.remote.add", h.remoteFileAdd)
	mux.HandleFunc("POST /api/files.remote.add", h.remoteFileAdd)
	mux.HandleFunc("GET /api/files.remote.info", h.remoteFileInfo)
	mux.HandleFunc("POST /api/files.remote.info", h.remoteFileInfo)
	mux.HandleFunc("GET /api/files.remote.list", h.remoteFilesList)
	mux.HandleFunc("POST /api/files.remote.list", h.remoteFilesList)
	mux.HandleFunc("GET /api/files.remote.remove", h.remoteFileRemove)
	mux.HandleFunc("POST /api/files.remote.remove", h.remoteFileRemove)
	mux.HandleFunc("GET /api/files.remote.share", h.remoteFileShare)
	mux.HandleFunc("POST /api/files.remote.share", h.remoteFileShare)
	mux.HandleFunc("GET /api/files.remote.update", h.remoteFileUpdate)
	mux.HandleFunc("POST /api/files.remote.update", h.remoteFileUpdate)
	mux.HandleFunc("GET /api/files.sharedPublicURL", h.shareFilePublic)
	mux.HandleFunc("POST /api/files.sharedPublicURL", h.shareFilePublic)
	mux.HandleFunc("GET /api/files.revokePublicURL", h.revokeFilePublic)
	mux.HandleFunc("POST /api/files.revokePublicURL", h.revokeFilePublic)
	mux.HandleFunc("GET /api/openid.connect.token", h.openIDConnectToken)
	mux.HandleFunc("POST /api/openid.connect.token", h.openIDConnectToken)
	mux.HandleFunc("GET /api/openid.connect.userInfo", h.openIDConnectUserInfo)
	mux.HandleFunc("POST /api/openid.connect.userInfo", h.openIDConnectUserInfo)
	mux.HandleFunc("GET /api/files.getUploadURLExternal", h.filesGetUploadURLExternal)
	mux.HandleFunc("POST /api/files.getUploadURLExternal", h.filesGetUploadURLExternal)
	mux.HandleFunc("GET /api/files.completeUploadExternal", h.filesCompleteUploadExternal)
	mux.HandleFunc("POST /api/files.completeUploadExternal", h.filesCompleteUploadExternal)
	// Not a method: the authenticated download of a stored file.
	mux.HandleFunc("GET /api/files/{file}", h.downloadFile)
	mux.HandleFunc("GET /api/files/{file}/thumb/{size}", h.downloadFileThumb)
	// Registered last and least specifically, so it claims only what nothing else
	// does: an unknown method name and a verb no route declares.
	mux.HandleFunc("/api/", h.unknownMethod)
}

// registerSurfaces registers the routes outside /api/. They are not Web API
// methods, so the Web API method budget does not front them; incoming webhooks
// carry their own documented per-webhook allowance (limitedIncomingWebhook).
func (h Handler) registerSurfaces(mux *http.ServeMux) {
	mux.HandleFunc("GET /internal/slack-lists/download.csv", h.downloadListCSV)
	mux.HandleFunc("GET /internal/exports/workflow-step-responses.csv", h.downloadWorkflowStepResponsesCSV)
	mux.HandleFunc("GET /files/public/{token}", h.downloadPublicFile)
	mux.HandleFunc("GET /users/{workspace}/{user}/photo/{token}", h.downloadUserPhoto)
	mux.HandleFunc("GET /emoji/{workspace}/{token}", h.downloadEmojiImage)
	mux.HandleFunc("GET /avatars/{workspace}/{user}/{file}", h.defaultAvatar)
	mux.HandleFunc("GET /team-icons/{workspace}/{file}", h.defaultTeamIcon)
	mux.HandleFunc("POST /services/{workspace}/{app}/{secret}", h.limitedIncomingWebhook)
	mux.HandleFunc("POST /services/triggers/{workspace}/{trigger}/{secret}", h.workflowTriggerWebhook)
	mux.HandleFunc("POST /internal/admin/incoming-webhooks/create", h.adminIncomingWebhookCreate)
	mux.HandleFunc("POST /internal/admin/incoming-webhooks/enable", h.adminIncomingWebhookEnable)
	mux.HandleFunc("POST /internal/files/external/{upload}", h.externalFileUpload)
}

// blocksValidate checks blocks, a message or a view without a token: the
// official Java SDK calls it without one, its rate-limit table noting that
// blocks.validate "requires no token". Nothing it answers depends on who asks.
func (h Handler) blocksValidate(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	names := []string{"blocks", "message", "view"}
	selected := ""
	for _, name := range names {
		if strings.TrimSpace(fields[name]) == "" {
			continue
		}
		if selected != "" {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": false, "error": "invalid_arguments",
				"response_metadata": map[string]any{"messages": []string{"must provide exactly one of `blocks`, `view`, or `message`"}},
			})
			return
		}
		selected = name
	}
	if selected == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "error": "invalid_arguments",
			"response_metadata": map[string]any{"messages": []string{"must provide exactly one of `blocks`, `view`, or `message`"}},
		})
		return
	}
	raw := json.RawMessage(fields[selected])
	var problems []blockkit.Error
	switch selected {
	case "blocks":
		problems, err = blockkit.ValidateBlocks(raw, "", 100)
	case "message":
		problems, err = blockkit.ValidateMessage(raw)
	case "view":
		problems, err = blockkit.ValidateView(raw)
	}
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "error": "invalid_arguments",
			"response_metadata": map[string]any{"messages": []string{err.Error()}},
		})
		return
	}
	if len(problems) != 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "invalid_" + selected, "errors": problems})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// unknownMethod answers anything under /api/ that no registered route claims.
//
// net/http.ServeMux answered a typo with a text/plain "404 page not found" and a
// wrong verb with a text/plain "Method Not Allowed", both at a non-200 status.
// No Slack SDK can parse either: every one of them decodes the body as JSON and
// keys on `ok`. Every response on /api/* has to be an envelope, so this is the
// catch-all the mux never had. It is registered without a method and without a
// trailing route, so it is the least specific pattern under /api/ and is reached
// only when nothing else matches: an unknown method name, or a verb other than
// GET and POST (every known method is registered for both — see
// registerWebAPI).
//
// `unknown_method` is not in any of the pinned enums — the snapshot describes no
// routing failure at all — so it is recorded as a deviation. It is the name Slack
// itself uses for this case.
func (h Handler) unknownMethod(w http.ResponseWriter, _ *http.Request) {
	writeError(w, "unknown_method")
}

func (h Handler) appsConnectionsOpen(w http.ResponseWriter, r *http.Request) {
	if h.appAuthenticator == nil || h.socketMode == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "socket_mode_unavailable"})
		return
	}
	// The four authentication outcomes are distinct everywhere else in this
	// transport; collapsing them here told an app holding a revoked token that it
	// had sent no credential, and a missing connections:write grant produced no
	// `needed`/`provided` at all.
	principal, err := h.appAuthenticator.Authenticate(r)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	recordGrantedScopes(r, principal)
	if err := requireAnyScope(r, principal, auth.ScopeConnectionsWrite); err != nil {
		writeAuthError(w, err)
		return
	}
	if principal.AppID == "" {
		writeError(w, "invalid_auth")
		return
	}
	// The connection URL follows the origin the client reached this method on
	// (X-Forwarded-Proto included), so an SDK pointed at a TLS-terminating
	// proxy is handed a wss:// URL on the same host. An operator-configured
	// Socket Mode host still wins.
	result, err := h.socketMode.OpenForToken(r.Context(), principal.AppID, requestOrigin(r), principal.CredentialHash)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, "invalid_auth")
		return
	}
	if errors.Is(err, store.ErrSocketModeConnectionLimit) {
		// Holding the maximum number of connections is a temporary condition
		// that clears when one closes. It used to fall through to fatal_error,
		// which every official Socket Mode client treats as permanent. Slack
		// documents no dedicated code for it; 429 with Retry-After and
		// `ratelimited` is the answer every official client retries on its own —
		// python-slack-sdk's SocketModeClient retries this method only on that
		// exact code.
		writeRateLimited(w, socketmode.ConnectionLimitRetryAfter)
		return
	}
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "url": result.URL})
}

func (h Handler) appsDatastorePut(w http.ResponseWriter, r *http.Request) {
	h.appsDatastoreWrite(w, r, false, false)
}

func (h Handler) appsDatastoreUpdate(w http.ResponseWriter, r *http.Request) {
	h.appsDatastoreWrite(w, r, true, false)
}

func (h Handler) appsDatastoreBulkPut(w http.ResponseWriter, r *http.Request) {
	h.appsDatastoreWrite(w, r, false, true)
}

func (h Handler) appsDatastoreWrite(w http.ResponseWriter, r *http.Request, merge, bulk bool) {
	principal, fields, ok := h.appDatastoreWriteRequest(w, r)
	if !ok {
		return
	}
	datastore := strings.TrimSpace(fields["datastore"])
	if datastore == "" {
		writeError(w, "invalid_arguments")
		return
	}
	var items []string
	if bulk {
		var rawItems []json.RawMessage
		if json.Unmarshal([]byte(fields["items"]), &rawItems) != nil || len(rawItems) == 0 || len(rawItems) > 25 {
			writeError(w, "invalid_arguments")
			return
		}
		items = make([]string, len(rawItems))
		for index, item := range rawItems {
			if !jsonIsObject(item) {
				writeError(w, "invalid_arguments")
				return
			}
			items[index] = string(item)
		}
	} else {
		if !jsonIsObject(json.RawMessage(fields["item"])) {
			writeError(w, "invalid_arguments")
			return
		}
		items = []string{fields["item"]}
	}
	stored, err := h.Messages.PutAppDatastoreItems(
		r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, datastore, items, merge,
	)
	if err != nil {
		writeAppDatastoreError(w, err)
		return
	}
	if bulk {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "datastore": datastore, "failed_items": []any{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "datastore": datastore, "item": json.RawMessage(stored[0])})
}

func (h Handler) appsDatastoreGet(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.appDatastoreReadRequest(w, r)
	if !ok {
		return
	}
	datastore, id := strings.TrimSpace(fields["datastore"]), strings.TrimSpace(fields["id"])
	if datastore == "" || id == "" {
		writeError(w, "invalid_arguments")
		return
	}
	items, err := h.Messages.GetAppDatastoreItems(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, datastore, []string{id})
	if err != nil {
		writeAppDatastoreError(w, err)
		return
	}
	item := any(map[string]any{})
	if len(items) != 0 {
		item = json.RawMessage(items[0])
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "datastore": datastore, "item": item})
}

func (h Handler) appsDatastoreBulkGet(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.appDatastoreReadRequest(w, r)
	if !ok {
		return
	}
	datastore, ids := strings.TrimSpace(fields["datastore"]), datastoreIDs(fields["ids"])
	if datastore == "" || len(ids) == 0 || len(ids) > 25 {
		writeError(w, "invalid_arguments")
		return
	}
	items, err := h.Messages.GetAppDatastoreItems(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, datastore, ids)
	if err != nil {
		writeAppDatastoreError(w, err)
		return
	}
	encoded := make([]json.RawMessage, len(items))
	for index, item := range items {
		encoded[index] = json.RawMessage(item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "datastore": datastore, "items": encoded})
}

func (h Handler) appsDatastoreQuery(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.appDatastoreReadRequest(w, r)
	if !ok {
		return
	}
	datastore := strings.TrimSpace(fields["datastore"])
	limit := 100
	if raw := strings.TrimSpace(fields["limit"]); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, "invalid_arguments")
			return
		}
		limit = parsed
	}
	if datastore == "" || limit < 1 || limit > 1000 {
		writeError(w, "invalid_arguments")
		return
	}
	page, err := h.Messages.QueryAppDatastoreItems(
		r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, datastore,
		domain.AppDatastoreQuery{
			Expression: fields["expression"], ExpressionAttributes: fields["expression_attributes"], ExpressionValues: fields["expression_values"],
			Page: domain.PageRequest{Limit: limit, Cursor: domain.Cursor(strings.TrimSpace(fields["cursor"]))},
		},
	)
	if err != nil {
		writeAppDatastoreError(w, err)
		return
	}
	items := make([]json.RawMessage, len(page.Items))
	for index, item := range page.Items {
		items[index] = json.RawMessage(item)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "datastore": datastore, "items": items,
		"response_metadata": map[string]string{"next_cursor": string(page.NextCursor)},
	})
}

func (h Handler) appsDatastoreCount(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.appDatastoreReadRequest(w, r)
	if !ok {
		return
	}
	datastore := strings.TrimSpace(fields["datastore"])
	if datastore == "" {
		writeError(w, "invalid_arguments")
		return
	}
	count, err := h.Messages.CountAppDatastoreItems(
		r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, datastore,
		domain.AppDatastoreQuery{
			Expression: fields["expression"], ExpressionAttributes: fields["expression_attributes"], ExpressionValues: fields["expression_values"],
		},
	)
	if err != nil {
		writeAppDatastoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "datastore": datastore, "count": count})
}

func (h Handler) appsDatastoreDelete(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.appDatastoreWriteRequest(w, r)
	if !ok {
		return
	}
	datastore, id := strings.TrimSpace(fields["datastore"]), strings.TrimSpace(fields["id"])
	if datastore == "" || id == "" {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.DeleteAppDatastoreItems(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, datastore, []string{id}); err != nil {
		writeAppDatastoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) appsDatastoreBulkDelete(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.appDatastoreWriteRequest(w, r)
	if !ok {
		return
	}
	datastore, ids := strings.TrimSpace(fields["datastore"]), datastoreIDs(fields["ids"])
	if datastore == "" || len(ids) == 0 || len(ids) > 25 {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.DeleteAppDatastoreItems(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, datastore, ids); err != nil {
		writeAppDatastoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "datastore": datastore, "failed_items": []any{}})
}

func (h Handler) appDatastoreReadRequest(w http.ResponseWriter, r *http.Request) (auth.Principal, map[string]string, bool) {
	principal, err := h.authenticate(r, auth.ScopeDatastoreRead)
	return h.decodeAppDatastoreRequest(w, r, principal, err)
}

func (h Handler) appDatastoreWriteRequest(w http.ResponseWriter, r *http.Request) (auth.Principal, map[string]string, bool) {
	principal, err := h.authenticate(r, auth.ScopeDatastoreWrite)
	return h.decodeAppDatastoreRequest(w, r, principal, err)
}

func (h Handler) decodeAppDatastoreRequest(w http.ResponseWriter, r *http.Request, principal auth.Principal, err error) (auth.Principal, map[string]string, bool) {
	if err != nil {
		writeAuthError(w, err)
		return auth.Principal{}, nil, false
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return auth.Principal{}, nil, false
	}
	requested := domain.AppID(strings.TrimSpace(fields["app_id"]))
	switch principal.TokenType {
	case "bot":
		if principal.AppID == "" || (requested != "" && requested != principal.AppID) {
			writeError(w, "invalid_app_id")
			return auth.Principal{}, nil, false
		}
	case "user":
		if requested == "" {
			writeError(w, "invalid_arguments")
			return auth.Principal{}, nil, false
		}
		principal.AppID = requested
	default:
		writeError(w, "not_allowed_token_type")
		return auth.Principal{}, nil, false
	}
	return principal, fields, true
}

func datastoreIDs(raw string) []string {
	values := strings.Split(raw, ",")
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			result = append(result, value)
		}
	}
	return result
}

func writeAppDatastoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrAppDatastoreNotFound):
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "error": "datastore_error",
			"errors": []map[string]string{{
				"code": "datastore_config_not_found", "message": "The datastore configuration could not be found", "pointer": "/datastores",
			}},
		})
	case errors.Is(err, domain.ErrInvalidDatastoreItem):
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "error": "datastore_error",
			"errors": []map[string]string{{"code": "invalid_item", "message": err.Error(), "pointer": "/item"}},
		})
	case errors.Is(err, domain.ErrInvalidDatastoreQuery), errors.Is(err, domain.ErrInvalidCursor), errors.Is(err, store.ErrInvalidArgument):
		writeError(w, "invalid_arguments")
	case errors.Is(err, domain.ErrAppNotHosted):
		writeError(w, "app_not_hosted")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, "invalid_app_id")
	default:
		writeError(w, mapServiceError(err, "invalid_app_id"))
	}
}

// apiTest echoes the arguments it received under `args`, on success as well as
// on the error a caller forces with `error` — that echo is what the method is
// for, and SDK smoke tests assert it. A JSON body's nested values are echoed as
// the structure they arrived as; only `error` keeps its scalar contract, since
// it becomes the response's error code. The credential is never echoed.
func (h Handler) apiTest(w http.ResponseWriter, r *http.Request) {
	nested := map[string]json.RawMessage{}
	fields, err := decodeArguments(w, r, func(name string, value json.RawMessage) (string, error) {
		if name == "error" || jsonIsString(value) {
			return normalizeJSONField(name, value)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, value); err != nil {
			return "", decodeFailure("invalid_json", "field is not valid JSON")
		}
		nested[name] = json.RawMessage(compact.Bytes())
		return compact.String(), nil
	})
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	args := make(map[string]any, len(fields))
	for name, value := range fields {
		if name == "token" {
			continue
		}
		if raw, ok := nested[name]; ok {
			args[name] = raw
			continue
		}
		args[name] = value
	}
	if errorName := strings.TrimSpace(fields["error"]); errorName != "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": errorName, "args": args})
		return
	}
	response := map[string]any{"ok": true}
	if len(args) != 0 {
		response["args"] = args
	}
	writeJSON(w, http.StatusOK, response)
}

func (h Handler) history(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticateConversation(r, conversationHistoryGrant)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	request, err := normalizeHistoryRequest(fields, "invalid_ts_oldest", "invalid_ts_latest")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if _, ok := h.authorizedConversation(w, r, principal, conversationHistoryGrant, request.Channel, "channel_not_found"); !ok {
		return
	}
	// Slack history is newest-first, and it is channel history: thread
	// replies are listed only when they were also sent to the channel.
	request.Page.Descending = true
	page, err := h.Messages.History(r.Context(), principal.WorkspaceID, principal.UserID, request.Channel, domain.HistoryRequest{Page: request.Page, Window: request.Window, RootsOnly: true})
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	messages, err := h.projectMessages(r, principal, request.Channel, page.Messages)
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	withholdOtherAppsMetadata(messages, page.Messages, principal.AppID, request.IncludeAllMetadata)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": messages, "has_more": page.HasMore, "response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}})
}

func (h Handler) replies(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticateConversation(r, conversationHistoryGrant)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	request, err := normalizeHistoryRequest(fields, "invalid_arg_name", "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	timestamp := domain.MessageTimestamp(strings.TrimSpace(fields["ts"]))
	if _, err := domain.ParseMessageTimestamp(timestamp); err != nil {
		// /conversations.replies enumerates thread_not_found, not
		// invalid_arguments, for a ts that names no thread.
		writeError(w, "thread_not_found")
		return
	}
	if _, ok := h.authorizedConversation(w, r, principal, conversationHistoryGrant, request.Channel, "channel_not_found"); !ok {
		return
	}
	page, err := h.Messages.Replies(r.Context(), principal.WorkspaceID, principal.UserID, request.Channel, timestamp, domain.ThreadRequest{Page: request.Page, Window: request.Window})
	if err != nil {
		writeError(w, mapServiceError(err, "thread_not_found"))
		return
	}
	messages, err := h.projectMessages(r, principal, request.Channel, page.Messages)
	if err != nil {
		writeError(w, mapServiceError(err, "thread_not_found"))
		return
	}
	withholdOtherAppsMetadata(messages, page.Messages, principal.AppID, request.IncludeAllMetadata)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": messages, "has_more": page.HasMore, "response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}})
}

type historyRequest struct {
	Channel domain.ConversationID
	Page    domain.PageRequest
	Window  domain.MessageWindow
	// IncludeAllMetadata is include_all_metadata, which both reads take.
	IncludeAllMetadata bool
}

// withholdOtherAppsMetadata applies include_all_metadata to a projected page.
// @slack/web-api 8.2.0 describes the argument as "Return all metadata
// associated with messages. Defaults to `false`."; the pinned OpenAPI does not
// declare it. "All" is read against what is returned without it: the metadata
// the calling app attached itself, so an app reading back its own messages
// still sees what it posted, while another app's event payloads are returned
// only on request. A token with no app attached no metadata. They used to be
// returned to every reader whatever it asked.
func withholdOtherAppsMetadata(projected []map[string]any, messages []domain.Message, appID domain.AppID, includeAll bool) {
	if includeAll {
		return
	}
	for index, message := range messages {
		if index < len(projected) && (appID == "" || message.AppID != appID) {
			delete(projected[index], "metadata")
		}
	}
}

// normalizeHistoryRequest decodes the window /conversations.history and
// /conversations.replies share. The two operations do not share an enum:
// history declares invalid_ts_latest and invalid_ts_oldest, replies declares
// neither, so the caller supplies the code its own enum carries.
//
// The window is handed to the store as part of the keyset read. It used to be
// applied to the fetched page afterwards, so `latest=<ts>&inclusive=true&limit=1`
// fetched the newest message, filtered it out, and answered an empty page.
func normalizeHistoryRequest(fields map[string]string, invalidOldest, invalidLatest string) (historyRequest, error) {
	channel := strings.TrimSpace(fields["channel"])
	if channel == "" {
		// Both operations enumerate channel_not_found as the missing-channel error.
		return historyRequest{}, decodeFailure("channel_not_found", "channel is required")
	}
	limit, err := clampLimit(fields["limit"], 100, 200)
	if err != nil {
		return historyRequest{}, err
	}
	// Neither /conversations.history nor /conversations.replies declares
	// invalid_cursor; both declare invalid_arg_name.
	cursor, err := decodeMessageCursor(fields["cursor"], "invalid_arg_name")
	if err != nil {
		return historyRequest{}, err
	}
	window := domain.MessageWindow{}
	if raw := strings.TrimSpace(fields["oldest"]); raw != "" {
		value, err := domain.ParseTimestampBound(raw)
		if err != nil {
			return historyRequest{}, decodeFailure(invalidOldest, "oldest is not a Slack timestamp")
		}
		window.Oldest = unboundedAtEpoch(value)
	}
	if raw := strings.TrimSpace(fields["latest"]); raw != "" {
		value, err := domain.ParseTimestampBound(raw)
		if err != nil {
			return historyRequest{}, decodeFailure(invalidLatest, "latest is not a Slack timestamp")
		}
		window.Latest = unboundedAtEpoch(value)
	}
	inclusive, err := parseBoolField(fields["inclusive"])
	if err != nil {
		return historyRequest{}, decodeFailure("invalid_arg_name", "inclusive must be a boolean")
	}
	window.Inclusive = inclusive
	includeAllMetadata, err := parseBoolField(fields["include_all_metadata"])
	if err != nil {
		return historyRequest{}, decodeFailure("invalid_arg_name", "include_all_metadata must be a boolean")
	}
	return historyRequest{Channel: domain.ConversationID(channel), Page: domain.PageRequest{Limit: limit, Cursor: cursor}, Window: window, IncludeAllMetadata: includeAllMetadata}, nil
}

// unboundedAtEpoch reads a bound of 0 as no bound. Slack documents 0 as the
// default `oldest`, and SDKs send it explicitly; clients send `latest=0` to
// mean "now", its default.
func unboundedAtEpoch(value time.Time) time.Time {
	if value.Equal(time.Unix(0, 0)) {
		return time.Time{}
	}
	return value
}

func (h Handler) authTest(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	workspace, err := h.Messages.WorkspaceInfo(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	teamName := strings.TrimSpace(workspace.Name)
	if teamName == "" {
		teamName = string(workspace.ID)
	}
	// `url` is the workspace's own URL. It was the fixed "http://localhost/",
	// which is wrong on every deployment but a developer's laptop; Bolt and the
	// SDKs build links from it.
	response := map[string]any{"ok": true, "url": h.origin(r) + "/", "team": teamName, "team_id": workspace.ID, "user": string(principal.UserID), "user_id": principal.UserID}
	if principal.TokenType.IsBot() {
		response["bot_id"] = principal.BotID
		response["is_enterprise_install"] = false
	}
	writeJSON(w, http.StatusOK, response)
}

func (h Handler) authTeamsList(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if principal.AppID == "" {
		writeError(w, "not_allowed_token_type")
		return
	}
	limit, err := clampLimit(fields["limit"], 100, 1000)
	if err != nil {
		writeError(w, "invalid_limit")
		return
	}
	cursor, err := decodeCursor(fields["cursor"], "invalid_cursor")
	if err != nil {
		writeError(w, "invalid_cursor")
		return
	}
	includeIcon, err := parseBoolField(fields["include_icon"])
	if err != nil {
		writeError(w, "invalid_arguments")
		return
	}
	page, err := h.Messages.AuthorizedAppWorkspaces(
		r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID,
		domain.PageRequest{Limit: limit, Cursor: cursor},
	)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	teams := make([]map[string]any, 0, len(page.Workspaces))
	for _, workspace := range page.Workspaces {
		team := map[string]any{"id": workspace.ID, "name": workspace.Name}
		if includeIcon {
			team["icon"] = map[string]any{
				"image_34": workspace.IconURL, "image_44": workspace.IconURL,
				"image_68": workspace.IconURL, "image_88": workspace.IconURL,
				"image_102": workspace.IconURL, "image_132": workspace.IconURL,
				"image_default": strings.TrimSpace(workspace.IconURL) == "",
			}
		}
		teams = append(teams, team)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "teams": teams,
		"response_metadata": map[string]any{"next_cursor": page.NextCursor},
	})
}

// foreignWorkspace reports the first workspace in values that is not the
// principal's own. Cross-workspace attachment is rejected at the wire boundary
// so that a service or store that only validates existence cannot be talked into
// a cross-tenant write.
func foreignWorkspace(values []domain.WorkspaceID, own domain.WorkspaceID) (domain.WorkspaceID, bool) {
	for _, value := range values {
		if value != own {
			return value, true
		}
	}
	return "", false
}

func permissionScopes(principal auth.Principal) []string {
	values := make([]string, 0, len(principal.Scopes))
	for scope := range principal.Scopes {
		values = append(values, string(scope))
	}
	sort.Strings(values)
	return values
}

func permissionInfo(workspaceID domain.WorkspaceID, scopes []string) map[string]any {
	resource := func(ids []string) map[string]any {
		return map[string]any{"ids": ids, "wildcard": false}
	}
	empty := func() map[string]any {
		return map[string]any{"resources": resource([]string{}), "scopes": []string{}}
	}
	return map[string]any{
		"app_home": empty(),
		"channel":  empty(),
		"group":    empty(),
		"im":       empty(),
		"mpim":     empty(),
		"team":     map[string]any{"resources": resource([]string{string(workspaceID)}), "scopes": scopes},
	}
}

func (h Handler) appsPermissionsScopesList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scopes": []map[string]any{{
		"app_home": []string{},
		"channel":  []string{},
		"group":    []string{},
		"im":       []string{},
		"mpim":     []string{},
		"team":     permissionScopes(principal),
		"user":     []string{},
	}}})
}

func (h Handler) appsPermissionsResourcesList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	limit, err := clampLimit(fields["limit"], 100, 100)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["cursor"]) != "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "resources": []map[string]string{}, "response_metadata": map[string]string{"next_cursor": ""}})
		return
	}
	resources := []map[string]string{}
	if limit > 0 {
		resources = append(resources, map[string]string{"id": string(principal.WorkspaceID), "type": "team"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "resources": resources, "response_metadata": map[string]string{"next_cursor": ""}})
}

func (h Handler) appsEventAuthorizationsList(w http.ResponseWriter, r *http.Request) {
	// Slack requires an app-level token in the Authorization header because
	// this method can return installations across several user/bot tokens.
	if strings.TrimSpace(r.Header.Get("Authorization")) == "" {
		writeError(w, "not_authed")
		return
	}
	principal, err := h.authenticateApp(r, auth.ScopeAuthorizationsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	appID, sequence, eventID, err := events.ParseEventContext(fields["event_context"])
	if err != nil {
		writeError(w, "invalid_event_context")
		return
	}
	if domain.AppID(appID) != principal.AppID {
		writeError(w, "auth_mismatch")
		return
	}
	records, err := h.Messages.ListAppEventsAfter(r.Context(), principal.AppID, sequence-1, 1)
	if err != nil {
		writeError(w, mapServiceError(err, "internal_error"))
		return
	}
	if len(records) != 1 || records[0].Sequence != sequence || !events.EventIDBelongsToRecord(eventID, records[0].Event.ID) {
		writeError(w, "invalid_event_context")
		return
	}
	grants := records[0].Event.Authorizations
	// One post can fan out into message and app_mention with different
	// authorizations. Resolve the specific callback named by this context.
	if records[0].Event.Topic == "message.created" {
		bodies, err := events.SlackEventBodies(records[0], appID)
		if err != nil {
			writeError(w, "invalid_event_context")
			return
		}
		grants = nil
		for index, body := range bodies {
			if events.SlackEventID(records[0], index, len(bodies)) == eventID {
				grants, err = events.SlackEventBodyAuthorizations(body)
				break
			}
		}
		if err != nil || len(grants) == 0 {
			writeError(w, "invalid_event_context")
			return
		}
	}
	authorizations := make([]map[string]any, 0, len(grants))
	for _, authorization := range grants {
		authorizations = append(authorizations, map[string]any{
			"enterprise_id":         authorization.EnterpriseID,
			"team_id":               authorization.TeamID,
			"user_id":               authorization.UserID,
			"is_bot":                authorization.IsBot,
			"is_enterprise_install": authorization.IsEnterpriseInstall,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "authorizations": authorizations})
}

func (h Handler) appsPermissionsUsersList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	limit, err := clampLimit(fields["limit"], 100, 100)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	resources := []map[string]any{}
	if strings.TrimSpace(fields["cursor"]) == "" && limit > 0 {
		resources = append(resources, map[string]any{"id": principal.UserID, "scopes": permissionScopes(principal)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "resources": resources, "response_metadata": map[string]string{"next_cursor": ""}})
}

func parsePermissionScopes(raw string) []string {
	return domain.NormalizeScopes(strings.Fields(strings.ReplaceAll(raw, ",", " ")))
}

func (h Handler) appsPermissionsRequest(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	h.requestAppPermissionsWithFields(w, r, fields, "")
}

func (h Handler) appsPermissionsUsersRequest(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["user"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	h.requestAppPermissionsWithFields(w, r, fields, domain.UserID(strings.TrimSpace(fields["user"])))
}

func (h Handler) requestAppPermissionsWithFields(w http.ResponseWriter, r *http.Request, fields map[string]string, target domain.UserID) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	scopes := parsePermissionScopes(fields["scopes"])
	triggerID := strings.TrimSpace(fields["trigger_id"])
	if len(scopes) == 0 || triggerID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.RequestAppPermissions(r.Context(), principal.WorkspaceID, principal.UserID, target, scopes, triggerID); err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) viewsOpen(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	value, err := h.Messages.OpenView(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, viewTrigger(fields), fields["view"], principal.FunctionExecutionID)
	if err != nil {
		writeError(w, viewMethodError(err))
		return
	}
	writeViewResponse(w, value)
}

// viewTrigger is what views.open and views.push open a modal with: the
// trigger_id of an interaction, or the interactivity_pointer Slack sends a
// function (in function_data interactivity and in an interactivity input),
// which names the same short-lived trigger.
func viewTrigger(fields map[string]string) string {
	if trigger := strings.TrimSpace(fields["trigger_id"]); trigger != "" {
		return trigger
	}
	return strings.TrimSpace(fields["interactivity_pointer"])
}

func (h Handler) viewsPublish(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	target := domain.UserID(strings.TrimSpace(fields["user_id"]))
	if target == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.PublishView(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, target, fields["view"], strings.TrimSpace(fields["hash"]))
	if err != nil {
		if errors.Is(err, domain.ErrAppHomeNotEnabled) {
			writeError(w, "not_enabled")
			return
		}
		writeError(w, viewMethodError(err))
		return
	}
	writeViewResponse(w, value)
}

func (h Handler) viewsPush(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	value, err := h.Messages.PushView(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, viewTrigger(fields), fields["view"], principal.FunctionExecutionID)
	if err != nil {
		writeError(w, viewMethodError(err))
		return
	}
	writeViewResponse(w, value)
}

func (h Handler) viewsUpdate(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	value, err := h.Messages.UpdateView(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, strings.TrimSpace(fields["view_id"]), strings.TrimSpace(fields["external_id"]), fields["view"], strings.TrimSpace(fields["hash"]))
	if err != nil {
		writeError(w, viewMethodError(err))
		return
	}
	writeViewResponse(w, value)
}

// viewMethodError names a views.* failure with the codes Slack's method
// references document. The legacy OpenAPI snapshot declares no enum for
// views.*, so each non-pinned name is recorded in
// error_mapping_completeness_test.go.
func viewMethodError(err error) string {
	switch {
	case errors.Is(err, domain.ErrTriggerExchanged):
		return "exchanged_trigger_id"
	case errors.Is(err, domain.ErrTriggerExpired):
		return "expired_trigger_id"
	case errors.Is(err, domain.ErrInvalidTrigger):
		return "invalid_trigger_id"
	case errors.Is(err, domain.ErrViewPushLimit):
		return "push_limit_reached"
	}
	return mapServiceErrorNamed(err, "not_found", "invalid_arguments", "duplicate_external_id")
}

// viewResponse renders a stored view. It used to panic when the stored payload was
// not a JSON object, turning a read of durable data into an unhandled HTTP 500
// with no `ok` field and killing the serving goroutine. A payload this handler
// cannot render is now a handled `invalid_view`.
func viewResponse(value domain.View) (map[string]any, error) {
	result := make(map[string]any)
	if err := json.Unmarshal([]byte(value.Payload), &result); err != nil {
		return nil, decodeFailure("invalid_view", "stored view payload is not a JSON object")
	}
	result["id"] = value.ID
	result["app_id"] = value.AppID
	result["team_id"] = value.WorkspaceID
	result["hash"] = value.Hash
	result["root_view_id"] = value.RootViewID
	result["previous_view_id"] = value.PreviousViewID
	result["external_id"] = value.ExternalID
	state := any(map[string]any{"values": map[string]any{}})
	if strings.TrimSpace(value.State) != "" {
		if err := json.Unmarshal([]byte(value.State), &state); err != nil {
			return nil, decodeFailure("invalid_view", "stored view state is not valid JSON")
		}
	}
	result["state"] = state
	return result, nil
}

func writeViewResponse(w http.ResponseWriter, value domain.View) {
	rendered, err := viewResponse(value)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "view": rendered})
}

func (h Handler) workflowStepCompleted(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, auth.ScopeWorkflowStepsExecute)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if err := h.Messages.WorkflowStepCompleted(r.Context(), principal.WorkspaceID, principal.UserID, strings.TrimSpace(fields["workflow_step_execute_id"]), fields["outputs"]); err != nil {
		writeError(w, mapServiceError(err, "invalid_arguments"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) workflowStepFailed(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, auth.ScopeWorkflowStepsExecute)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if err := h.Messages.WorkflowStepFailed(r.Context(), principal.WorkspaceID, principal.UserID, strings.TrimSpace(fields["workflow_step_execute_id"]), fields["error"]); err != nil {
		writeError(w, mapServiceError(err, "invalid_arguments"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) workflowUpdateStep(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, auth.ScopeWorkflowStepsExecute)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if err := h.Messages.WorkflowUpdateStep(r.Context(), principal.WorkspaceID, principal.UserID, strings.TrimSpace(fields["workflow_step_edit_id"]), fields["inputs"], fields["outputs"], fields["step_name"], fields["step_image_url"]); err != nil {
		writeError(w, mapServiceError(err, "invalid_arguments"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) functionsCompleteSuccess(w http.ResponseWriter, r *http.Request) {
	fields, principal, ok := h.functionCompletionFields(w, r, "outputs")
	if !ok {
		return
	}
	var outputs map[string]json.RawMessage
	if err := json.Unmarshal([]byte(fields["outputs"]), &outputs); err != nil || outputs == nil {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.CompleteFunction(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, domain.WorkflowStepID(strings.TrimSpace(fields["function_execution_id"])), fields["outputs"], ""); err != nil {
		writeFunctionCompletionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) functionsCompleteError(w http.ResponseWriter, r *http.Request) {
	fields, principal, ok := h.functionCompletionFields(w, r, "error")
	if !ok {
		return
	}
	if err := h.Messages.CompleteFunction(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, domain.WorkflowStepID(strings.TrimSpace(fields["function_execution_id"])), "", fields["error"]); err != nil {
		writeFunctionCompletionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) functionCompletionFields(w http.ResponseWriter, r *http.Request, requiredField string) (map[string]string, auth.Principal, bool) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return nil, auth.Principal{}, false
	}
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return nil, auth.Principal{}, false
	}
	if strings.TrimSpace(fields["function_execution_id"]) == "" || strings.TrimSpace(fields[requiredField]) == "" {
		writeError(w, "invalid_arg_name")
		return nil, auth.Principal{}, false
	}
	// An execution-scoped token answers for its own execution only.
	if principal.FunctionExecutionID != "" && principal.FunctionExecutionID != domain.WorkflowStepID(strings.TrimSpace(fields["function_execution_id"])) {
		writeError(w, "access_denied")
		return nil, auth.Principal{}, false
	}
	return fields, principal, true
}

func writeFunctionCompletionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrFunctionAccessDenied):
		writeError(w, "access_denied")
	case errors.Is(err, domain.ErrFunctionNotRunning), errors.Is(err, store.ErrConflict):
		writeError(w, "execution_not_in_running_state")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, "function_execution_not_found")
	case errors.Is(err, domain.ErrInvalidWorkflowStep), errors.Is(err, store.ErrInvalidArgument):
		writeError(w, "invalid_arguments")
	default:
		writeError(w, mapServiceError(err, "invalid_arguments"))
	}
}

func (h Handler) functionPermissionRequest(w http.ResponseWriter, r *http.Request) (map[string]string, auth.Principal, domain.AppID, bool) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return nil, auth.Principal{}, "", false
	}
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return nil, auth.Principal{}, "", false
	}
	appID := principal.AppID
	if supplied := domain.AppID(strings.TrimSpace(fields["function_app_id"])); supplied != "" {
		if principal.AppID != "" && supplied != principal.AppID {
			writeError(w, "access_denied")
			return nil, auth.Principal{}, "", false
		}
		appID = supplied
	}
	if appID == "" || strings.TrimSpace(fields["function_id"]) == "" && strings.TrimSpace(fields["function_callback_id"]) == "" {
		writeError(w, "function_not_found")
		return nil, auth.Principal{}, "", false
	}
	return fields, principal, appID, true
}

func functionPermissionResponse(value domain.AutomationPermission, users []domain.User) map[string]any {
	response := map[string]any{"ok": true, "permission_type": value.PermissionType}
	renderedUsers := make([]map[string]any, 0, len(users))
	for _, user := range users {
		renderedUsers = append(renderedUsers, map[string]any{
			"user_id": user.ID, "username": user.Name, "email": user.Email,
		})
	}
	response["users"] = renderedUsers
	if len(value.TeamIDs) != 0 {
		response["team_ids"] = value.TeamIDs
	}
	if len(value.OrgIDs) != 0 {
		response["org_ids"] = value.OrgIDs
	}
	return response
}

func (h Handler) functionPermissionUsers(ctx context.Context, principal auth.Principal, value domain.AutomationPermission) ([]domain.User, error) {
	users := make([]domain.User, 0, len(value.UserIDs))
	for _, userID := range value.UserIDs {
		user, err := h.Messages.UserInfo(ctx, principal.WorkspaceID, principal.UserID, userID)
		if err != nil {
			return nil, err
		}
		users = append(users, user)
	}
	return users, nil
}

func writeFunctionPermissionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, "function_not_found")
	case errors.Is(err, domain.ErrAutomationUserNotFound):
		writeError(w, "user_not_found")
	case errors.Is(err, domain.ErrAutomationChannelNotFound),
		errors.Is(err, domain.ErrAutomationTeamNotFound),
		errors.Is(err, domain.ErrAutomationOrgNotFound),
		errors.Is(err, domain.ErrAutomationEntitiesEmpty):
		writeError(w, "invalid_named_entities")
	case errors.Is(err, domain.ErrFunctionAccessDenied):
		writeError(w, "access_denied")
	case errors.Is(err, domain.ErrInvalidWorkflowStep), errors.Is(err, store.ErrInvalidArgument):
		writeError(w, "invalid_arguments")
	default:
		writeError(w, mapServiceError(err, "invalid_arguments"))
	}
}

func (h Handler) functionsDistributionsPermissionsList(w http.ResponseWriter, r *http.Request) {
	fields, principal, appID, ok := h.functionPermissionRequest(w, r)
	if !ok {
		return
	}
	value, err := h.Messages.GetFunctionPermission(r.Context(), principal.WorkspaceID, principal.UserID, appID, fields["function_id"], fields["function_callback_id"])
	if err != nil {
		writeFunctionPermissionError(w, err)
		return
	}
	users, err := h.functionPermissionUsers(r.Context(), principal, value)
	if err != nil {
		writeFunctionPermissionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, functionPermissionResponse(value, users))
}

func (h Handler) functionsDistributionsPermissionsSet(w http.ResponseWriter, r *http.Request) {
	fields, principal, appID, ok := h.functionPermissionRequest(w, r)
	if !ok {
		return
	}
	permissionType := domain.PermissionType(strings.TrimSpace(fields["permission_type"]))
	if permissionType == "" {
		writeError(w, "permission_type_required")
		return
	}
	if !permissionType.Valid() {
		writeError(w, "invalid_permission_type")
		return
	}
	value := domain.AutomationPermission{
		PermissionType: permissionType,
		UserIDs:        parseIDList[domain.UserID](fields["user_ids"]),
		TeamIDs:        parseIDList[domain.WorkspaceID](fields["team_ids"]),
		OrgIDs:         parseIDList[string](fields["org_ids"]),
	}
	value, err := h.Messages.SetFunctionPermission(r.Context(), principal.WorkspaceID, principal.UserID, appID, fields["function_id"], fields["function_callback_id"], value)
	if err != nil {
		writeFunctionPermissionError(w, err)
		return
	}
	users, err := h.functionPermissionUsers(r.Context(), principal, value)
	if err != nil {
		writeFunctionPermissionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, functionPermissionResponse(value, users))
}

func mergeUserIDs(current []domain.UserID, changes []domain.UserID, add bool) []domain.UserID {
	values := make(map[domain.UserID]struct{}, len(current)+len(changes))
	for _, id := range current {
		values[id] = struct{}{}
	}
	for _, id := range changes {
		if add {
			values[id] = struct{}{}
		} else {
			delete(values, id)
		}
	}
	result := make([]domain.UserID, 0, len(values))
	for id := range values {
		result = append(result, id)
	}
	sort.Slice(result, func(left, right int) bool { return result[left] < result[right] })
	return result
}

func (h Handler) mutateFunctionPermission(w http.ResponseWriter, r *http.Request, add bool) {
	fields, principal, appID, ok := h.functionPermissionRequest(w, r)
	if !ok {
		return
	}
	current, err := h.Messages.GetFunctionPermission(r.Context(), principal.WorkspaceID, principal.UserID, appID, fields["function_id"], fields["function_callback_id"])
	if err != nil {
		writeFunctionPermissionError(w, err)
		return
	}
	if current.PermissionType != domain.PermissionNamedEntities {
		writeError(w, "invalid_permission_type")
		return
	}
	changes := parseIDList[domain.UserID](fields["user_ids"])
	if len(changes) == 0 {
		writeError(w, "invalid_arguments")
		return
	}
	current.UserIDs = mergeUserIDs(current.UserIDs, changes, add)
	if len(current.UserIDs) == 0 {
		writeError(w, "invalid_arguments")
		return
	}
	current, err = h.Messages.SetFunctionPermission(r.Context(), principal.WorkspaceID, principal.UserID, appID, fields["function_id"], fields["function_callback_id"], current)
	if err != nil {
		writeFunctionPermissionError(w, err)
		return
	}
	users, err := h.functionPermissionUsers(r.Context(), principal, current)
	if err != nil {
		writeFunctionPermissionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, functionPermissionResponse(current, users))
}

func (h Handler) functionsDistributionsPermissionsAdd(w http.ResponseWriter, r *http.Request) {
	h.mutateFunctionPermission(w, r, true)
}

func (h Handler) functionsDistributionsPermissionsRemove(w http.ResponseWriter, r *http.Request) {
	h.mutateFunctionPermission(w, r, false)
}

func triggerPermissionRequest(w http.ResponseWriter, r *http.Request) (map[string]string, domain.WorkflowTriggerID, bool) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return nil, "", false
	}
	triggerID := domain.WorkflowTriggerID(strings.TrimSpace(fields["trigger_id"]))
	if triggerID == "" {
		writeError(w, "trigger_not_found")
		return nil, "", false
	}
	return fields, triggerID, true
}

func requireTriggerApp(w http.ResponseWriter, principal auth.Principal) bool {
	if principal.AppID == "" {
		writeError(w, "trigger_not_found")
		return false
	}
	return true
}

func triggerPermissionResponse(value domain.AutomationPermission) map[string]any {
	return map[string]any{
		"ok": true, "permission_type": value.PermissionType, "user_ids": value.UserIDs,
		"channel_ids": value.ChannelIDs, "team_ids": value.TeamIDs, "org_ids": value.OrgIDs,
	}
}

func writeTriggerPermissionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, "trigger_not_found")
	case errors.Is(err, domain.ErrAutomationUserNotFound):
		writeError(w, "user_not_found")
	case errors.Is(err, domain.ErrAutomationChannelNotFound):
		writeError(w, "channel_not_found")
	case errors.Is(err, domain.ErrAutomationTeamNotFound):
		writeError(w, "team_not_found")
	case errors.Is(err, domain.ErrAutomationOrgNotFound):
		writeError(w, "org_not_found")
	case errors.Is(err, domain.ErrAutomationEntitiesEmpty):
		writeError(w, "named_entities_cannot_be_empty")
	case errors.Is(err, domain.ErrFunctionAccessDenied), errors.Is(err, domain.ErrWorkflowPermissionDenied):
		writeError(w, "access_denied")
	case errors.Is(err, domain.ErrInvalidWorkflowStep), errors.Is(err, store.ErrInvalidArgument):
		writeError(w, "invalid_arguments")
	default:
		writeError(w, mapServiceError(err, "invalid_arguments"))
	}
}

func (h Handler) workflowsTriggersPermissionsList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeTriggersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	_, triggerID, ok := triggerPermissionRequest(w, r)
	if !ok {
		return
	}
	if !requireTriggerApp(w, principal) {
		return
	}
	value, err := h.Messages.GetTriggerPermission(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, triggerID)
	if err != nil {
		writeTriggerPermissionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, triggerPermissionResponse(value))
}

func (h Handler) workflowsTriggersPermissionsSet(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeTriggersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, triggerID, ok := triggerPermissionRequest(w, r)
	if !ok {
		return
	}
	if !requireTriggerApp(w, principal) {
		return
	}
	permissionType := domain.PermissionType(strings.TrimSpace(fields["permission_type"]))
	if !permissionType.SettableBy() || permissionType == domain.PermissionNoOne {
		writeError(w, "invalid_permission_type")
		return
	}
	value := domain.AutomationPermission{
		PermissionType: permissionType,
		UserIDs:        parseIDList[domain.UserID](fields["user_ids"]), ChannelIDs: parseIDList[domain.ConversationID](fields["channel_ids"]),
		TeamIDs: parseIDList[domain.WorkspaceID](fields["team_ids"]), OrgIDs: parseIDList[string](fields["org_ids"]),
	}
	value, err = h.Messages.SetTriggerPermission(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, triggerID, value)
	if err != nil {
		writeTriggerPermissionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, triggerPermissionResponse(value))
}

func mergeStringIDs[T ~string](current, changes []T, add bool) []T {
	values := make(map[T]struct{}, len(current)+len(changes))
	for _, id := range current {
		values[id] = struct{}{}
	}
	for _, id := range changes {
		if add {
			values[id] = struct{}{}
		} else {
			delete(values, id)
		}
	}
	result := make([]T, 0, len(values))
	for id := range values {
		result = append(result, id)
	}
	sort.Slice(result, func(left, right int) bool { return result[left] < result[right] })
	return result
}

func (h Handler) mutateTriggerPermission(w http.ResponseWriter, r *http.Request, fields map[string]string, principal auth.Principal, triggerID domain.WorkflowTriggerID, add bool) {
	current, err := h.Messages.GetTriggerPermission(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, triggerID)
	if err != nil {
		writeTriggerPermissionError(w, err)
		return
	}
	if current.PermissionType != domain.PermissionNamedEntities {
		writeError(w, "invalid_permission_type")
		return
	}
	current.UserIDs = mergeStringIDs(current.UserIDs, parseIDList[domain.UserID](fields["user_ids"]), add)
	current.ChannelIDs = mergeStringIDs(current.ChannelIDs, parseIDList[domain.ConversationID](fields["channel_ids"]), add)
	current.TeamIDs = mergeStringIDs(current.TeamIDs, parseIDList[domain.WorkspaceID](fields["team_ids"]), add)
	current.OrgIDs = mergeStringIDs(current.OrgIDs, parseIDList[string](fields["org_ids"]), add)
	if len(current.UserIDs)+len(current.ChannelIDs)+len(current.TeamIDs)+len(current.OrgIDs) == 0 {
		writeError(w, "invalid_arguments")
		return
	}
	current, err = h.Messages.SetTriggerPermission(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, triggerID, current)
	if err != nil {
		writeTriggerPermissionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, triggerPermissionResponse(current))
}

func (h Handler) workflowsTriggersPermissionsAdd(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeTriggersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, triggerID, ok := triggerPermissionRequest(w, r)
	if !ok {
		return
	}
	if !requireTriggerApp(w, principal) {
		return
	}
	h.mutateTriggerPermission(w, r, fields, principal, triggerID, true)
}

func (h Handler) workflowsTriggersPermissionsRemove(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeTriggersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, triggerID, ok := triggerPermissionRequest(w, r)
	if !ok {
		return
	}
	if !requireTriggerApp(w, principal) {
		return
	}
	h.mutateTriggerPermission(w, r, fields, principal, triggerID, false)
}

func (h Handler) workflowsFeaturedList(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, auth.ScopeBookmarksRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	channelIDs := parseIDList[domain.ConversationID](fields["channel_ids"])
	values, err := h.Messages.ListFeaturedWorkflows(r.Context(), principal.WorkspaceID, principal.UserID, channelIDs)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, "channel_not_found")
		} else {
			writeError(w, mapServiceError(err, "error_invalid_channels"))
		}
		return
	}
	grouped := make(map[domain.ConversationID][]map[string]any, len(channelIDs))
	for _, value := range values {
		grouped[value.ConversationID] = append(grouped[value.ConversationID], map[string]any{"id": value.TriggerID, "title": value.Title})
	}
	rendered := make([]map[string]any, 0, len(channelIDs))
	for _, channelID := range channelIDs {
		triggers := grouped[channelID]
		if triggers == nil {
			triggers = []map[string]any{}
		}
		rendered = append(rendered, map[string]any{"channel_id": channelID, "triggers": triggers})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "featured_workflows": rendered})
}

func (h Handler) setFeaturedWorkflows(w http.ResponseWriter, r *http.Request, mode string) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, auth.ScopeBookmarksWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	channelID := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	triggerIDs := parseIDList[domain.WorkflowTriggerID](fields["trigger_ids"])
	if mode != "set" {
		current, listErr := h.Messages.ListFeaturedWorkflows(r.Context(), principal.WorkspaceID, principal.UserID, []domain.ConversationID{channelID})
		if listErr != nil {
			writeError(w, mapServiceError(listErr, "error_modifying_workflows"))
			return
		}
		existing := make([]domain.WorkflowTriggerID, 0, len(current))
		for _, value := range current {
			existing = append(existing, value.TriggerID)
		}
		triggerIDs = mergeStringIDs(existing, triggerIDs, mode == "add")
	}
	if err := h.Messages.SetFeaturedWorkflows(r.Context(), principal.WorkspaceID, principal.UserID, channelID, triggerIDs); err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeError(w, "channel_not_found")
		case errors.Is(err, domain.ErrWorkflowPermissionDenied):
			writeError(w, "access_denied")
		default:
			writeError(w, mapServiceError(err, "error_modifying_workflows"))
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) workflowsFeaturedSet(w http.ResponseWriter, r *http.Request) {
	h.setFeaturedWorkflows(w, r, "set")
}

func (h Handler) workflowsFeaturedAdd(w http.ResponseWriter, r *http.Request) {
	h.setFeaturedWorkflows(w, r, "add")
}

func (h Handler) workflowsFeaturedRemove(w http.ResponseWriter, r *http.Request) {
	h.setFeaturedWorkflows(w, r, "remove")
}

func (h Handler) functionsWorkflowsStepsList(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	values, err := h.Messages.ListFunctionWorkflowSteps(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID,
		strings.TrimSpace(fields["function_id"]), domain.WorkflowID(strings.TrimSpace(fields["workflow_id"])),
		strings.TrimSpace(fields["workflow"]), domain.AppID(strings.TrimSpace(fields["workflow_app_id"])))
	if err != nil {
		if errors.Is(err, domain.ErrWorkflowFunctionNotFound) {
			writeError(w, "function_not_found")
		} else if errors.Is(err, store.ErrNotFound) {
			writeError(w, "unknown_workflow_id")
		} else {
			writeError(w, mapServiceError(err, "invalid_arguments"))
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "steps_versions": values})
}

func (h Handler) dialogOpen(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	// /dialog.open declares none of invalid_arguments. It declares missing_trigger
	// and missing_dialog for an absent argument and validation_errors for a
	// dialog it cannot accept.
	if strings.TrimSpace(fields["trigger_id"]) == "" {
		writeError(w, "missing_trigger")
		return
	}
	if strings.TrimSpace(fields["dialog"]) == "" {
		writeError(w, "missing_dialog")
		return
	}
	if err := h.Messages.OpenDialog(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, strings.TrimSpace(fields["trigger_id"]), fields["dialog"]); err != nil {
		reason := mapServiceErrorNamed(err, "validation_errors", "validation_errors", "")
		switch {
		case errors.Is(err, domain.ErrTriggerExchanged):
			reason = "trigger_exchanged"
		case errors.Is(err, domain.ErrTriggerExpired):
			reason = "trigger_expired"
		case errors.Is(err, domain.ErrInvalidTrigger):
			reason = "invalid_trigger"
		case errors.Is(err, domain.ErrAppMissingActionURL):
			reason = "app_missing_action_url"
		}
		writeError(w, reason)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) appsPermissionsInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "info": permissionInfo(principal.WorkspaceID, permissionScopes(principal))})
}

func (h Handler) appsUninstall(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	clientID := strings.TrimSpace(fields["client_id"])
	clientSecret := strings.TrimSpace(fields["client_secret"])
	if clientID == "" || clientSecret == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if principal.TokenType.IsBot() {
		writeError(w, "no_permission")
		return
	}
	if principal.AppID == "" {
		writeError(w, "invalid_auth")
		return
	}
	if err := h.Messages.UninstallApp(r.Context(), clientID, clientSecret, principal.WorkspaceID, principal.AppID); err != nil {
		switch {
		case errors.Is(err, domain.ErrBadOAuthClientSecret):
			writeError(w, "bad_client_secret")
		case errors.Is(err, domain.ErrInvalidOAuthClient):
			writeError(w, "invalid_client_id")
		case errors.Is(err, domain.ErrOAuthAppMismatch):
			writeError(w, "client_id_token_mismatch")
		default:
			writeError(w, mapServiceError(err, "fatal_error"))
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) authRevoke(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	token := headerToken(r)
	if token == "" {
		token = strings.TrimSpace(fields["token"])
	}
	if token == "" {
		writeError(w, "not_authed")
		return
	}
	principal, err := h.Authenticator.Authenticate(r)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	recordGrantedScopes(r, principal)
	test, err := parseBoolField(fields["test"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	if !test {
		if err := h.Messages.RevokeToken(r.Context(), token); err != nil {
			writeError(w, mapServiceError(err, "invalid_auth"))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked": !test})
}

func (h Handler) oauthAccess(w http.ResponseWriter, r *http.Request) {
	h.oauthExchange(w, r, false, false)
}

func (h Handler) oauthV2Access(w http.ResponseWriter, r *http.Request) {
	h.oauthExchange(w, r, true, false)
}

func (h Handler) oauthV2UserAccess(w http.ResponseWriter, r *http.Request) {
	h.oauthExchange(w, r, true, true)
}

func (h Handler) oauthV2ExchangeToken(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	clientID, clientSecret := strings.TrimSpace(fields["client_id"]), strings.TrimSpace(fields["client_secret"])
	if basicID, basicSecret, ok := r.BasicAuth(); ok {
		if clientID != "" && clientID != basicID || clientSecret != "" && clientSecret != basicSecret {
			writeError(w, "invalid_client_id")
			return
		}
		if clientID == "" {
			clientID = basicID
		}
		if clientSecret == "" {
			clientSecret = basicSecret
		}
	}
	token, err := h.Messages.OAuthV2ExchangeToken(r.Context(), clientID, clientSecret, fields["token"])
	if err != nil {
		writeError(w, oauthExchangeFailure(err, "invalid_auth"))
		return
	}
	writeJSON(w, http.StatusOK, oauthV2TokenResponse(h.origin(r), token, false))
}

func (h Handler) appsManifestValidate(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	token, reason := appConfigurationToken(r, fields)
	if reason != "" {
		writeError(w, reason)
		return
	}
	problems, err := h.Messages.ValidateAppManifest(r.Context(), token, fields["app_id"], fields["manifest"])
	if err != nil {
		writeError(w, appManifestServiceError(err))
		return
	}
	writeAppManifestValidation(w, problems)
}

func (h Handler) appsManifestCreate(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	token, reason := appConfigurationToken(r, fields)
	if reason != "" {
		writeError(w, reason)
		return
	}
	problems, err := h.Messages.ValidateAppManifest(r.Context(), token, "", fields["manifest"])
	if err != nil {
		writeError(w, appManifestServiceError(err))
		return
	}
	if len(problems) != 0 {
		writeAppManifestValidation(w, problems)
		return
	}
	app, credentials, err := h.Messages.CreateAppFromManifest(r.Context(), token, fields["manifest"], domain.WorkspaceID(strings.TrimSpace(fields["team_id"])))
	if err != nil {
		reason := appManifestServiceError(err)
		if errors.Is(err, store.ErrNotFound) && strings.TrimSpace(fields["team_id"]) != "" {
			reason = "invalid_team_id"
		}
		writeError(w, reason)
		return
	}
	parsed, _ := appmanifest.Parse(fields["manifest"])
	query := url.Values{"client_id": []string{credentials.ClientID}}
	if len(parsed.BotScopes) != 0 {
		query.Set("scope", strings.Join(parsed.BotScopes, ","))
	}
	if len(parsed.UserScopes) != 0 {
		query.Set("user_scope", strings.Join(parsed.UserScopes, ","))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"app_id": app.ID,
		"credentials": map[string]string{
			"client_id":          credentials.ClientID,
			"client_secret":      credentials.ClientSecret,
			"verification_token": credentials.VerificationToken,
			"signing_secret":     credentials.SigningSecret,
		},
		"oauth_authorize_url": h.origin(r) + "/oauth/v2/authorize?" + query.Encode(),
	})
}

func (h Handler) appsManifestExport(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	token, reason := appConfigurationToken(r, fields)
	if reason != "" {
		writeError(w, reason)
		return
	}
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	if appID == "" {
		writeError(w, "invalid_app_id")
		return
	}
	_, manifest, err := h.Messages.ExportAppManifest(r.Context(), token, appID)
	if err != nil {
		writeError(w, appManifestServiceError(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "manifest": json.RawMessage(manifest)})
}

func (h Handler) appsManifestUpdate(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	token, reason := appConfigurationToken(r, fields)
	if reason != "" {
		writeError(w, reason)
		return
	}
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	if appID == "" {
		writeError(w, "invalid_app_id")
		return
	}
	problems, err := h.Messages.ValidateAppManifest(r.Context(), token, string(appID), fields["manifest"])
	if err != nil {
		writeError(w, appManifestServiceError(err))
		return
	}
	if len(problems) != 0 {
		writeAppManifestValidation(w, problems)
		return
	}
	_, previous, err := h.Messages.ExportAppManifest(r.Context(), token, appID)
	if err != nil {
		writeError(w, appManifestServiceError(err))
		return
	}
	before, _ := appmanifest.Parse(previous)
	after, _ := appmanifest.Parse(fields["manifest"])
	app, err := h.Messages.UpdateAppFromManifest(r.Context(), token, appID, fields["manifest"])
	if err != nil {
		writeError(w, appManifestServiceError(err))
		return
	}
	permissionsUpdated := !sameStringSet(before.BotScopes, after.BotScopes) || !sameStringSet(before.UserScopes, after.UserScopes)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "app_id": app.ID, "permissions_updated": permissionsUpdated})
}

func (h Handler) appsManifestDelete(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	token, reason := appConfigurationToken(r, fields)
	if reason != "" {
		writeError(w, reason)
		return
	}
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	if appID == "" {
		writeError(w, "invalid_app_id")
		return
	}
	if err := h.Messages.DeleteDeveloperApp(r.Context(), token, appID); err != nil {
		writeError(w, appManifestServiceError(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) toolingTokensRotate(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	refreshToken := strings.TrimSpace(fields["refresh_token"])
	if refreshToken == "" {
		writeError(w, "invalid_refresh_token")
		return
	}
	value, err := h.Messages.RotateAppConfigurationToken(r.Context(), refreshToken)
	if err != nil {
		reason := "fatal_error"
		if errors.Is(err, domain.ErrAppConfigurationAuthentication) {
			reason = "invalid_refresh_token"
		}
		writeError(w, reason)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"token":         value.Token,
		"refresh_token": value.RefreshToken,
		"team_id":       value.WorkspaceID,
		"user_id":       value.UserID,
		"iat":           value.IssuedAt.Unix(),
		"exp":           value.ExpiresAt.Unix(),
	})
}

func appConfigurationToken(r *http.Request, fields map[string]string) (string, string) {
	fromHeader := headerToken(r)
	bodyToken := strings.TrimSpace(fields["token"])
	if fromHeader != "" && bodyToken != "" && fromHeader != bodyToken {
		return "", "invalid_auth"
	}
	if fromHeader != "" {
		return fromHeader, ""
	}
	if bodyToken != "" {
		return bodyToken, ""
	}
	return "", "not_authed"
}

func appManifestServiceError(err error) string {
	switch {
	case errors.Is(err, domain.ErrAppConfigurationAuthentication):
		return "invalid_auth"
	case errors.Is(err, domain.ErrInvalidAppManifest):
		return "invalid_manifest"
	case errors.Is(err, store.ErrNotFound):
		return "invalid_app_id"
	case errors.Is(err, store.ErrConflict):
		return "app_manifest_update_failed"
	default:
		return "fatal_error"
	}
}

func writeAppManifestValidation(w http.ResponseWriter, problems []appmanifest.Error) {
	if len(problems) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "errors": []appmanifest.Error{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "invalid_manifest", "errors": problems})
}

func sameStringSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	values := make(map[string]struct{}, len(left))
	for _, value := range left {
		values[value] = struct{}{}
	}
	for _, value := range right {
		if _, exists := values[value]; !exists {
			return false
		}
	}
	return true
}

func (h Handler) oauthExchange(w http.ResponseWriter, r *http.Request, v2, userOnly bool) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	clientID, clientSecret := strings.TrimSpace(fields["client_id"]), strings.TrimSpace(fields["client_secret"])
	if basicID, basicSecret, ok := r.BasicAuth(); ok {
		if clientID != "" && clientID != basicID || clientSecret != "" && clientSecret != basicSecret {
			writeError(w, "invalid_client_id")
			return
		}
		if clientID == "" {
			clientID = basicID
		}
		if clientSecret == "" {
			clientSecret = basicSecret
		}
	}
	if v2 {
		grantType := strings.TrimSpace(fields["grant_type"])
		if grantType != "" && grantType != "authorization_code" {
			if grantType != "refresh_token" {
				writeError(w, "invalid_grant_type")
				return
			}
		}
	}
	refreshing := v2 && strings.TrimSpace(fields["grant_type"]) == "refresh_token"
	if v2 && !refreshing && strings.TrimSpace(fields["code"]) == "" {
		writeError(w, "invalid_code")
		return
	}
	var token domain.OAuthToken
	if refreshing {
		token, err = h.Messages.OAuthV2Refresh(r.Context(), clientID, clientSecret, fields["refresh_token"])
	} else if v2 {
		token, err = h.Messages.OAuthV2Exchange(r.Context(), clientID, clientSecret, fields["code"], fields["redirect_uri"], userOnly)
	} else {
		token, err = h.Messages.OAuthExchange(r.Context(), clientID, clientSecret, fields["code"], fields["redirect_uri"])
	}
	if err != nil {
		reason := "invalid_code"
		if refreshing {
			reason = "invalid_refresh_token"
		}
		writeError(w, oauthExchangeFailure(err, reason))
		return
	}
	if !v2 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "access_token": token.AccessToken, "app_id": token.AppID, "team_id": token.WorkspaceID, "team_name": token.WorkspaceName, "scope": strings.Join(token.Scopes, ","), "token_type": token.TokenType})
		return
	}
	// A code redeemed for a user token — a user-scope-only install — is
	// answered the way oauth.v2.user.access answers: the credential under
	// authed_user and no bot fields at the top level.
	writeJSON(w, http.StatusOK, oauthV2TokenResponse(h.origin(r), token, userOnly || !refreshing && !token.TokenType.IsBot()))
}

// oauthExchangeFailure names a failed code or token exchange. The client and
// redirect failures have their own codes in Slack's contract; a code or token
// that is simply not redeemable is the caller's notFound; everything else is
// classified like any other service failure rather than flattened into
// invalid_code, which told a caller whose request never reached the code that
// the code was bad.
func oauthExchangeFailure(err error, notFound string) string {
	switch {
	case errors.Is(err, domain.ErrBadOAuthClientSecret):
		return "bad_client_secret"
	case errors.Is(err, domain.ErrInvalidOAuthClient):
		return "invalid_client_id"
	case errors.Is(err, store.ErrOAuthRedirectMismatch):
		return "bad_redirect_uri"
	case errors.Is(err, domain.ErrInvalidOAuth):
		return notFound
	default:
		return mapServiceError(err, notFound)
	}
}

func oauthV2TokenResponse(origin string, token domain.OAuthToken, userOnly bool) map[string]any {
	response := map[string]any{"ok": true, "access_token": token.AccessToken, "app_id": token.AppID, "scope": strings.Join(token.Scopes, ","), "token_type": token.TokenType, "team": map[string]any{"id": token.WorkspaceID, "name": token.WorkspaceName}, "enterprise": nil, "is_enterprise_install": false}
	if token.RefreshToken != "" {
		response["refresh_token"] = token.RefreshToken
		response["expires_in"] = int64(oauthTokenLifetime / time.Second)
	}
	if userOnly {
		delete(response, "access_token")
		delete(response, "scope")
		delete(response, "token_type")
		delete(response, "refresh_token")
		delete(response, "expires_in")
		authedUser := map[string]any{"id": token.InstallerID, "access_token": token.AccessToken, "scope": strings.Join(token.Scopes, ","), "token_type": "user"}
		if token.RefreshToken != "" {
			authedUser["refresh_token"] = token.RefreshToken
			authedUser["expires_in"] = int64(oauthTokenLifetime / time.Second)
		}
		response["authed_user"] = authedUser
		return response
	}
	if token.TokenType.IsBot() {
		response["bot_user_id"] = token.UserID
		authedUser := map[string]any{"id": token.InstallerID}
		if token.AuthedUserAccessToken != "" {
			authedUser["access_token"] = token.AuthedUserAccessToken
			authedUser["scope"] = strings.Join(token.AuthedUserScopes, ",")
			authedUser["token_type"] = "user"
			if token.AuthedUserRefreshToken != "" {
				authedUser["refresh_token"] = token.AuthedUserRefreshToken
				authedUser["expires_in"] = int64(oauthTokenLifetime / time.Second)
			}
		}
		response["authed_user"] = authedUser
	} else {
		response["authed_user"] = map[string]any{"id": token.InstallerID}
	}
	// An install that requested the incoming-webhook scope and chose a channel
	// gets the minted hook back here, the one time the app ever sees its URL.
	if token.IncomingWebhookPath != "" {
		response["incoming_webhook"] = map[string]any{
			"channel":           "#" + token.IncomingWebhookChannelName,
			"channel_id":        token.IncomingWebhookChannel,
			"url":               originURL(origin, token.IncomingWebhookPath),
			"configuration_url": originURL(origin, token.IncomingWebhookConfigPath),
		}
	}
	return response
}

func (h Handler) botsInfo(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, auth.ScopeUsersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	botID := domain.BotID(strings.TrimSpace(fields["bot"]))
	value, err := h.Messages.BotInfo(r.Context(), principal.WorkspaceID, principal.UserID, botID)
	if err != nil {
		writeError(w, mapServiceError(err, "bot_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bot": map[string]any{"id": value.ID, "app_id": value.AppID, "user_id": value.UserID, "name": value.Name, "deleted": value.Deleted, "updated": value.UpdatedAt.Unix(), "icons": map[string]string{"image_36": value.Image36, "image_48": value.Image48, "image_72": value.Image72}}})
}

func (h Handler) migrationExchange(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, auth.ScopeTokensBasic)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	teamID := strings.TrimSpace(fields["team_id"])
	if teamID != "" && domain.WorkspaceID(teamID) != principal.WorkspaceID {
		// /migration.exchange declares not_enterprise_team, too_many_users and
		// invalid_arg_name. `invalid_team` belongs to /admin.conversations.create
		// and is not in this enum; a team_id naming another workspace is a rejected
		// argument here.
		writeError(w, "invalid_arg_name")
		return
	}
	rawIDs := strings.Fields(strings.ReplaceAll(fields["users"], ",", " "))
	ids := make([]domain.UserID, 0, len(rawIDs))
	for _, id := range rawIDs {
		ids = append(ids, domain.UserID(id))
	}
	toOld := false
	if raw := strings.TrimSpace(fields["to_old"]); raw != "" {
		toOld, err = strconv.ParseBool(raw)
		if err != nil {
			writeError(w, "invalid_arg_name")
			return
		}
	}
	value, err := h.Messages.MigrationExchange(r.Context(), principal.WorkspaceID, principal.UserID, ids, toOld)
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_arg_name"))
		return
	}
	mapping := make(map[string]string, len(value.UserIDMap))
	for key, item := range value.UserIDMap {
		mapping[string(key)] = string(item)
	}
	invalid := make([]string, 0, len(value.InvalidUserIDs))
	for _, item := range value.InvalidUserIDs {
		invalid = append(invalid, string(item))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "team_id": value.WorkspaceID, "user_id_map": mapping, "invalid_user_ids": invalid})
}

// team.info answers the caller's workspace, or the one `team` or `domain`
// names. Naming another workspace used to answer the caller's own as though it
// were the one asked for; it is now refused, because this deployment serves no
// other workspace's details (see the compatibility ledger).
func (h Handler) teamInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeTeamRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	team, err := h.Messages.WorkspaceInfo(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	if named := strings.TrimSpace(fields["team"]); named != "" && domain.WorkspaceID(named) != team.ID {
		writeError(w, "team_not_found")
		return
	}
	if named := strings.TrimSpace(fields["domain"]); named != "" && !strings.EqualFold(named, team.SlackDomain()) {
		writeError(w, "team_not_found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "team": teamResponse(h.origin(r), team)})
}

// teamPreferencesList exposes the workspace policies SameOldChat actually
// enforces. Most are product invariants rather than configurable-looking
// placeholders: files are allowed subject to the caller's scopes, profiles use
// display names, message editing has no workspace time limit, the general
// channel is not role-restricted, and any member may create a public channel.
// The last two are the administrator's workspace policy (domain.WorkspacePolicy),
// read as it is applied.
func (h Handler) teamPreferencesList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeTeamPreferencesRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if _, err := h.Messages.WorkspaceInfo(r.Context(), principal.WorkspaceID, principal.UserID); err != nil {
		writeError(w, mapServiceError(err, "invalid_team"))
		return
	}
	policy, err := h.Messages.WorkspacePolicy(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_team"))
		return
	}
	warnBeforeAtChannel := "always"
	if policy.BroadcastWarningOff {
		warnBeforeAtChannel = "never"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                             true,
		"display_real_names":             false,
		"disable_file_uploads":           "allow_all",
		"msg_edit_window_mins":           0,
		"who_can_post_general":           "everyone",
		"who_can_create_channel":         "regular",
		"who_can_create_private_channel": policyAudiencePreference(policy.PrivateChannelCreators),
		"warn_before_at_channel":         warnBeforeAtChannel,
	})
}

// policyAudiencePreference spells an audience in the vocabulary this method
// already uses for who_can_create_channel: "regular" is every member.
func policyAudiencePreference(audience domain.PolicyAudience) string {
	switch audience {
	case domain.PolicyAudienceAdmins:
		return "admin"
	case domain.PolicyAudienceOwners:
		return "owner"
	default:
		return "regular"
	}
}

// team.externalTeams.list reports the organizations this workspace shares
// channels with. It is administrative: the set of every organization a
// workspace is connected to is a statement about the workspace, where the
// organizations in one channel are already reported by conversations.info to
// anyone in that channel.
// team.externalTeams.list is a Slack Connect method, not an admin one: Slack
// grants it to the bot of an app an administrator installed, holding both
// conversations.connect:manage and team:read.
func (h Handler) externalTeamsList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeConversationsConnectManage)
	if err == nil && !principal.HasScope(auth.ScopeTeamRead) {
		err = missingScopeError{needed: []auth.Scope{auth.ScopeTeamRead}, provided: permissionScopes(principal)}
	}
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_cursor")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// The filters and the sort were ignored, so a caller asking for blocked
	// organizations was handed every connected one, in identifier order.
	// sort_field names team_name (the default), connection_status or
	// last_active_timestamp. Every connection here is connected and none
	// records when it was last active, so the latter two order nothing and
	// the page stays in name order, which is the tie-break either would use.
	switch strings.TrimSpace(fields["sort_field"]) {
	case "", "team_name", "connection_status", "last_active_timestamp":
	default:
		writeError(w, "invalid_arguments")
		return
	}
	switch strings.ToLower(strings.TrimSpace(fields["sort_direction"])) {
	case "", "asc":
	case "desc":
		request.Descending = true
	default:
		writeError(w, "invalid_arguments")
		return
	}
	filter := domain.ExternalTeamFilter{
		ConnectionStatus:  strings.ToUpper(strings.TrimSpace(fields["connection_status_filter"])),
		SlackConnectPrefs: parseIDList[string](fields["slack_connect_pref_filter"]),
		Workspaces:        parseIDList[domain.WorkspaceID](fields["workspace_filter"]),
	}
	if !filter.Valid() {
		writeError(w, "invalid_arguments")
		return
	}
	page, err := h.Messages.ExternalTeams(r.Context(), principal.WorkspaceID, principal.UserID, filter, request)
	if err != nil {
		writeError(w, mapServiceError(err, "not_an_admin"))
		return
	}
	teams := make([]map[string]any, 0, len(page.Teams))
	for _, team := range page.Teams {
		teams = append(teams, map[string]any{
			"team_id": string(team.ID), "team_name": team.Name,
			"connection_status": "connected", "slack_connect_pref": map[string]any{},
			"channel_count": team.Channels,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "organizations": teams,
		"response_metadata": map[string]any{"next_cursor": string(page.NextCursor)},
	})
}

// team.externalTeams.disconnect ends the connection with one organization
// across every channel it is in. The per-channel form is
// admin.conversations.disconnectShared; this is not that repeated, because an
// administrator ending a relationship wants it ended everywhere.
func (h Handler) externalTeamsDisconnect(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeConversationsConnectManage)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	target := strings.TrimSpace(fields["target_team"])
	if target == "" {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.DisconnectExternalTeam(r.Context(), principal.WorkspaceID, principal.UserID, domain.WorkspaceID(target)); err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) rtmConnect(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, auth.ScopeRTMStream)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	token := strings.TrimSpace(fields["token"])
	if token == "" {
		token = headerToken(r)
	}
	if token == "" {
		writeError(w, "invalid_auth")
		return
	}
	team, err := h.Messages.WorkspaceInfo(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	user, err := h.Messages.UserInfo(r.Context(), principal.WorkspaceID, principal.UserID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	connection, err := h.Messages.CreateRTMConnection(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	// The scheme follows the request origin, X-Forwarded-Proto included. It
	// was read from r.TLS alone, so behind a TLS-terminating proxy every RTM
	// client was handed a ws:// URL the proxy does not serve.
	streamURL, err := socketmode.WebSocketURL(requestOrigin(r), "/rtm", url.Values{"session_id": []string{connection.ID}})
	if err != nil {
		writeError(w, "fatal_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "url": streamURL, "team": map[string]any{"id": team.ID, "name": team.Name, "domain": team.SlackDomain()}, "self": map[string]any{"id": user.ID, "name": user.Name}})
}

func (h Handler) teamProfileGet(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeUsersProfileRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	arguments, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// visibility filters the definitions: all (the default), visible, or
	// hidden. It was ignored, so a client asking for the visible fields got
	// the hidden ones too.
	visibility := strings.ToLower(strings.TrimSpace(arguments["visibility"]))
	if visibility != "" && visibility != "all" && visibility != "visible" && visibility != "hidden" {
		writeError(w, "invalid_arg_name")
		return
	}
	definitions, err := h.Messages.WorkspaceProfileFields(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_auth"))
		return
	}
	fields := make([]map[string]any, 0, len(definitions))
	for _, definition := range definitions {
		if (visibility == "visible" && definition.IsHidden) || (visibility == "hidden" && !definition.IsHidden) {
			continue
		}
		fields = append(fields, profileFieldDefinitionResponse(definition))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": map[string]any{"fields": fields}})
}

// profileFieldDefinitionResponse shapes one custom field definition the way
// team.profile.get reports it: possible_values carries an options_list's menu
// and is null for every other type, and options is null because this deployment
// declares no per-option protection metadata.
func profileFieldDefinitionResponse(definition domain.ProfileFieldDefinition) map[string]any {
	var possibleValues any
	if definition.Type == domain.ProfileFieldOptionsList {
		possibleValues = definition.PossibleValues
	}
	return map[string]any{
		"id": definition.ID, "ordering": definition.Ordering, "label": definition.Label,
		"hint": definition.Hint, "type": string(definition.Type),
		"possible_values": possibleValues, "options": nil, "is_hidden": definition.IsHidden,
	}
}

func (h Handler) teamBillableInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdmin)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	target := domain.UserID(strings.TrimSpace(fields["user"]))
	value, err := h.Messages.TeamBillableInfo(r.Context(), principal.WorkspaceID, principal.UserID, target)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	result := make(map[string]map[string]any, len(value.Users))
	for _, user := range value.Users {
		result[string(user.UserID)] = map[string]any{"billing_active": user.BillingActive}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "billable_info": result})
}

func (h Handler) accessLogs(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdmin)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// Two paginations reach this method. The pinned schema's count and page,
	// and the cursor and limit every current client sends: a limit-only call
	// used to be answered with the first 100 rows and no cursor, so it never
	// learned the rest existed. A cursor names a page of a given size, which
	// is the position the access log's (date_last DESC, ...) order has.
	limit, err := clampLimit(fields["count"], 100, 1000)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["count"]) == "" {
		if limit, err = clampLimit(fields["limit"], 100, 1000); err != nil {
			writeDecodeError(w, err)
			return
		}
	}
	page, err := pageNumber(fields["page"])
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if raw := strings.TrimSpace(fields["cursor"]); raw != "" {
		var ok bool
		if page, limit, ok = decodeAccessLogCursor(domain.Cursor(raw)); !ok {
			writeError(w, "invalid_arg_name")
			return
		}
	}
	before := time.Time{}
	if raw := strings.TrimSpace(fields["before"]); raw != "" {
		seconds, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || seconds <= 0 {
			writeError(w, "invalid_arg_name")
			return
		}
		before = time.Unix(seconds, 0).UTC()
	}
	// Slack serves at most 100 pages of access logs and names the refusal.
	if page > domain.MaxAccessLogPages {
		writeError(w, "over_pagination_limit")
		return
	}
	value, err := h.Messages.ListAccessLogs(r.Context(), principal.WorkspaceID, principal.UserID, before, limit, page)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	logins := make([]map[string]any, 0, len(value.Logins))
	for _, login := range value.Logins {
		logins = append(logins, map[string]any{"count": login.Count, "country": nil, "date_first": login.FirstAt.Unix(), "date_last": login.CreatedAt.Unix(), "ip": login.IP, "isp": nil, "region": nil, "user_agent": login.UserAgent, "user_id": login.UserID, "username": login.Username})
	}
	nextCursor := domain.Cursor("")
	if value.HasMore && page < domain.MaxAccessLogPages {
		if nextCursor, err = domain.NewListCursor(strconv.Itoa(page+1) + ":" + strconv.Itoa(limit)); err != nil {
			writeError(w, "fatal_error")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "logins": logins, "paging": legacyPaging(limit, page, value.Total),
		"response_metadata": map[string]any{"next_cursor": string(nextCursor)}})
}

// decodeAccessLogCursor reads team.accessLogs' next_cursor: the page it
// names and the page size it was minted for.
func decodeAccessLogCursor(cursor domain.Cursor) (page, size int, ok bool) {
	raw, err := domain.DecodeListCursor(cursor)
	if err != nil {
		return 0, 0, false
	}
	pagePart, sizePart, found := strings.Cut(raw, ":")
	page, pageErr := strconv.Atoi(pagePart)
	size, sizeErr := strconv.Atoi(sizePart)
	if !found || pageErr != nil || sizeErr != nil || page < 1 || page > maxPageNumber || size < 1 || size > 1000 {
		return 0, 0, false
	}
	return page, size, true
}

// legacyPaging is the page-numbered `paging` object: count is the page size
// the caller asked for (Slack's own example answers count 100 for two
// results), total is the size of the whole collection, and pages is how many
// pages of that size cover it - never fewer than one. The access log used to
// answer count and total with the length of the page it returned.
func legacyPaging(count, page, total int) map[string]any {
	pages := 1
	if total > 0 {
		pages = (total + count - 1) / count
	}
	return map[string]any{"count": count, "page": page, "pages": pages, "total": total}
}

func (h Handler) integrationLogs(w http.ResponseWriter, r *http.Request) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	principal, err := h.authenticate(r, auth.ScopeAdmin)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	count, err := clampLimit(fields["count"], 100, 1000)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	page, err := pageNumber(fields["page"])
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	value, err := h.Messages.IntegrationLogs(r.Context(), principal.WorkspaceID, principal.UserID, fields["app_id"], fields["change_type"], fields["service_id"], fields["user"], count, page)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	logs := make([]map[string]any, 0, len(value.Logs))
	for _, item := range value.Logs {
		log := map[string]any{"app_id": item.AppID, "app_type": item.AppType, "change_type": item.ChangeType, "date": strconv.FormatInt(item.Date.Unix(), 10), "scope": item.Scope, "user_id": item.UserID, "user_name": item.UserName}
		if item.ChannelID != "" {
			log["channel"] = item.ChannelID
		}
		if item.ServiceID != "" {
			log["service_id"] = item.ServiceID
		}
		if item.ServiceType != "" {
			log["service_type"] = item.ServiceType
		}
		logs = append(logs, log)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "logs": logs, "paging": map[string]any{"count": count, "page": value.Page, "pages": value.Pages, "total": value.Total}})
}

func (h Handler) adminUsersList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teamID := strings.TrimSpace(fields["team_id"])
	if teamID != "" && domain.WorkspaceID(teamID) != principal.WorkspaceID {
		writeError(w, "invalid_arg_name")
		return
	}
	// is_active defaults to true: only active members unless the caller asks
	// for the deactivated ones. include_deactivated_user_workspaces chooses
	// which workspaces an org-token listing reports per member; with one
	// workspace there is no other to report, so it is validated and otherwise
	// changes nothing.
	activity := domain.MemberActivityActive
	if raw := strings.TrimSpace(fields["is_active"]); raw != "" {
		active, parseErr := parseBoolField(raw)
		if parseErr != nil {
			writeError(w, "invalid_arg_name")
			return
		}
		if !active {
			activity = domain.MemberActivityDeactivated
		}
	}
	if _, parseErr := parseBoolField(fields["include_deactivated_user_workspaces"]); parseErr != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	// decodeListRequestFields reads the already-decoded map. Calling decodeFields a
	// second time (which is what decodeListRequest did) saw an exhausted JSON body
	// and returned an empty map with no error, so a JSON admin.users.list silently
	// ignored `limit` and `cursor` and answered page one with the default limit.
	request, err := decodeListRequestFields(fields, "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// AdminListUsers carries the workspace membership the pinned 200 example shows
	// (is_admin, is_owner, is_primary_owner, is_restricted, …). Messages.Users
	// returns the plain projection, so admin.users.list used to omit every one of
	// those fields even though the admin projection already existed and was already
	// used by the web UI.
	page, err := h.Messages.AdminListUsers(r.Context(), principal.WorkspaceID, principal.UserID, activity, request)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	users := make([]map[string]any, 0, len(page.Users))
	for _, user := range page.Users {
		users = append(users, adminUserResponse(h.origin(r), user))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "users": users, "response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}})
}

func (h Handler) adminUsersRemove(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teamID, targetID := strings.TrimSpace(fields["team_id"]), domain.UserID(strings.TrimSpace(fields["user_id"]))
	if teamID == "" || domain.WorkspaceID(teamID) != principal.WorkspaceID || targetID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.RemoveUser(r.Context(), principal.WorkspaceID, principal.UserID, targetID); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminUsersSessionInvalidate(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if teamID := strings.TrimSpace(fields["team_id"]); teamID == "" || domain.WorkspaceID(teamID) != principal.WorkspaceID {
		writeError(w, "invalid_team")
		return
	}
	sessionID := strings.TrimSpace(fields["session_id"])
	if sessionID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	// RevokeSession takes the raw session secret and applies no workspace scoping
	// whatsoever, so an admin.users:write token from workspace A that observed a
	// session secret belonging to workspace B could revoke it. The handler cannot
	// close that hole: it has no way to read the session's workspace. See the
	// follow-up recorded for service.Messages.RevokeSession, which must take the
	// actor's workspace and reject a session that does not belong to it.
	if err := h.Messages.RevokeSession(r.Context(), sessionID); err != nil {
		writeError(w, mapServiceError(err, "not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminUsersSessionReset(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teamID, targetID := strings.TrimSpace(fields["team_id"]), domain.UserID(strings.TrimSpace(fields["user_id"]))
	if teamID != "" && domain.WorkspaceID(teamID) != principal.WorkspaceID || targetID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	clients, ok := sessionResetClients(fields)
	if !ok {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.ResetUserSessions(r.Context(), principal.WorkspaceID, principal.UserID, targetID, clients); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// users.discoverableContacts.lookup reports whether one address belongs to a
// member this workspace lets others find. Every published client sends `email`
// and reads `is_discoverable`; a workspace that hides itself answers false.
func (h Handler) usersDiscoverableContacts(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeUsersReadEmail)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	email := strings.TrimSpace(fields["email"])
	if email == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	users, err := h.Messages.DiscoverableContacts(r.Context(), principal.WorkspaceID, principal.UserID, []string{email})
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_arg_name"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "is_discoverable": len(users) > 0})
}

// admin.functions.list reports the functions the named apps declare. A
// function lives in a manifest, so the read parses the manifests; the page is
// cut from that sorted list, keyed by app and callback so a cursor names the
// same place however many apps were installed since.
func (h Handler) adminFunctionsList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminAppsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	appIDs := parseIDList[domain.AppID](fields["app_ids"])
	teamID := strings.TrimSpace(fields["team_id"])
	if len(appIDs) == 0 || (teamID != "" && domain.WorkspaceID(teamID) != principal.WorkspaceID) {
		writeError(w, "invalid_arg_name")
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_cursor")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	after, err := domain.DecodeListCursor(request.Cursor)
	if err != nil {
		writeError(w, "invalid_cursor")
		return
	}
	functions, err := h.Messages.AdminFunctions(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "not_an_admin"))
		return
	}
	named := make(map[domain.AppID]struct{}, len(appIDs))
	for _, appID := range appIDs {
		named[appID] = struct{}{}
	}
	page := make([]domain.AppFunction, 0, request.Limit+1)
	for _, function := range functions {
		if _, ok := named[function.AppID]; !ok || (after != "" && functionPosition(function) <= after) {
			continue
		}
		page = append(page, function)
		if len(page) > request.Limit {
			break
		}
	}
	nextCursor := domain.Cursor("")
	if len(page) > request.Limit {
		page = page[:request.Limit]
		if nextCursor, err = domain.NewListCursor(functionPosition(page[len(page)-1])); err != nil {
			writeError(w, "invalid_cursor")
			return
		}
	}
	payload := make([]map[string]any, 0, len(page))
	for _, function := range page {
		payload = append(payload, map[string]any{
			"app_id": string(function.AppID), "app_name": function.AppName,
			"callback_id": function.CallbackID, "title": function.Title,
			"description": function.Description, "type": "app",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "functions": payload,
		"response_metadata": map[string]any{"next_cursor": string(nextCursor)},
	})
}

// functionPosition is a function's place in AdminFunctions' (app, callback)
// order as one string. NUL sorts before every other byte and appears in
// neither identifier, so comparing positions compares the pairs.
func functionPosition(function domain.AppFunction) string {
	return string(function.AppID) + "\x00" + function.CallbackID
}

// admin.apps.requests.cancel withdraws a request nobody has decided.
func (h Handler) adminAppRequestCancel(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminAppsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	requestID := domain.AppRequestID(strings.TrimSpace(fields["request_id"]))
	if appID == "" && requestID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.AdminCancelAppRequest(r.Context(), principal.WorkspaceID, principal.UserID, appID, requestID); err != nil {
		writeError(w, mapServiceError(err, "app_request_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// admin.apps.uninstall removes apps from the workspace. apps.uninstall is the
// app's own, proven by its client credentials; an administrator holds no app's
// secret, so without this a workspace could approve an app and never take it
// back.
func (h Handler) adminAppsUninstall(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminAppsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// Every published client sends one app as app_id. team_ids and
	// enterprise_id say where to uninstall it from; this deployment is one
	// workspace, so either may name only it.
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	if appID == "" || !namesOnlyThisWorkspace(parseIDList[domain.WorkspaceID](fields["team_ids"]), principal.WorkspaceID) {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.AdminUninstallApps(r.Context(), principal.WorkspaceID, principal.UserID, []domain.AppID{appID}); err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// namesOnlyThisWorkspace reports whether a list of workspaces a request
// targets names this one and no other. An empty list targets the token's own.
func namesOnlyThisWorkspace(teams []domain.WorkspaceID, workspaceID domain.WorkspaceID) bool {
	for _, team := range teams {
		if team != workspaceID {
			return false
		}
	}
	return true
}

// admin.workflows.search lists every workflow in the workspace, including the
// drafts and abandoned workflows no member-facing directory shows — which are
// exactly the ones an administrator is looking for.
func (h Handler) adminWorkflowsSearch(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminWorkflowsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_cursor")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// The filters every published client sends. sort's one published value is
	// premium_runs; this deployment meters no premium runs, so every workflow
	// ties at zero and the order is the listing's own (see the ledger), and
	// num_trigger_ids sizes a trigger_ids list this response does not carry.
	noCollaborators, err := parseBoolField(fields["no_collaborators"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	search := domain.WorkflowSearch{
		Query: fields["query"], AppID: domain.AppID(strings.TrimSpace(fields["app_id"])),
		CollaboratorIDs: parseIDList[domain.UserID](fields["collaborator_ids"]),
		NoCollaborators: noCollaborators, Source: domain.WorkflowSource(strings.TrimSpace(fields["source"])),
	}
	if sort := strings.TrimSpace(fields["sort"]); !search.Valid() || (sort != "" && sort != "premium_runs") {
		writeError(w, "invalid_arg_name")
		return
	}
	if _, ok := sortDirection(fields["sort_dir"]); !ok {
		writeError(w, "invalid_arg_name")
		return
	}
	values, more, next, err := h.Messages.AdminWorkflows(r.Context(), principal.WorkspaceID, principal.UserID, search, request)
	if err != nil {
		writeError(w, mapServiceError(err, "not_an_admin"))
		return
	}
	workflows := make([]map[string]any, 0, len(values))
	for _, value := range values {
		workflows = append(workflows, map[string]any{
			"id": string(value.ID), "workflow_id": string(value.ID), "title": value.Title,
			"description": value.Description, "app_id": string(value.AppID),
			"creator_id": string(value.OwnerID), "collaborator_ids": managerIDStrings(value.ManagerIDs),
			"status": string(value.Status), "version": value.Version,
			"date_updated": value.UpdatedAt.UTC().Unix(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "workflows": workflows, "has_more": more,
		"response_metadata": map[string]any{"next_cursor": string(next)},
	})
}

func managerIDStrings(values []domain.UserID) []string {
	ids := make([]string, 0, len(values))
	for _, value := range values {
		ids = append(ids, string(value))
	}
	return ids
}

// admin.workflows.collaborators.add and .remove change who manages workflows,
// one name at a time. The whole-list form exists as well and is what the
// builder submits; these are for the case that form cannot express safely —
// two administrators each adding somebody, where a replacement computed before
// the other's change would silently drop it.
func (h Handler) adminWorkflowsCollaboratorsAdd(w http.ResponseWriter, r *http.Request) {
	h.adminWorkflowsCollaborators(w, r, true)
}

func (h Handler) adminWorkflowsCollaboratorsRemove(w http.ResponseWriter, r *http.Request) {
	h.adminWorkflowsCollaborators(w, r, false)
}

func (h Handler) adminWorkflowsCollaborators(w http.ResponseWriter, r *http.Request, adding bool) {
	principal, err := h.authenticate(r, auth.ScopeAdminWorkflowsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	ids := parseIDList[domain.WorkflowID](fields["workflow_ids"])
	collaborators := parseIDList[domain.UserID](fields["collaborator_ids"])
	if len(ids) == 0 || len(collaborators) == 0 {
		writeError(w, "invalid_arg_name")
		return
	}
	change := h.Messages.RemoveWorkflowCollaborators
	if adding {
		change = h.Messages.AddWorkflowCollaborators
	}
	if err := change(r.Context(), principal.WorkspaceID, principal.UserID, ids, collaborators); err != nil {
		writeError(w, mapServiceError(err, "workflow_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// admin.workflows.unpublish takes workflows out of service. It is not the
// owner's unpublish with a different caller: that path revalidates the steps
// and requires the owning app to still be installed, and an administrator most
// needs to stop exactly the workflows that would fail those checks.
func (h Handler) adminWorkflowsUnpublish(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminWorkflowsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	ids := parseIDList[domain.WorkflowID](fields["workflow_ids"])
	if len(ids) == 0 {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.AdminUnpublishWorkflows(r.Context(), principal.WorkspaceID, principal.UserID, ids); err != nil {
		writeError(w, mapServiceError(err, "workflow_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// apps.icon.set records what a client draws beside an app's messages. It is an
// app configuration method, so Slack asks for app_configurations:write.
func (h Handler) appsIconSet(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAppConfigurationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	iconURL := strings.TrimSpace(fields["image_url"])
	if appID == "" || iconURL == "" {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.SetAppIcon(r.Context(), principal.WorkspaceID, principal.UserID, appID, iconURL); err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// apps.auth.external.get and delete govern an app's credentials with services
// outside this deployment. The secret never leaves the store: a caller needs to
// know the credential exists and when it lapses, not what it is.
func (h Handler) appsAuthExternalGet(w http.ResponseWriter, r *http.Request) {
	principal, appID, fields, ok := h.appCredentialRequest(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(fields["external_token_id"])
	if id == "" {
		writeError(w, "invalid_arguments")
		return
	}
	value, err := h.Messages.ExternalAuthToken(r.Context(), principal.WorkspaceID, appID, id)
	if err != nil {
		writeError(w, mapServiceError(err, "token_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "external_token": map[string]any{
		"external_token_id": value.ID,
		"app_id":            string(value.AppID),
		"provider_name":     value.Provider,
		"date_updated":      value.CreatedAt.UTC().Unix(),
		"expires_at":        value.ExpiresAt.UTC().Unix(),
	}})
}

func (h Handler) appsAuthExternalDelete(w http.ResponseWriter, r *http.Request) {
	principal, appID, fields, ok := h.appCredentialRequest(w, r)
	if !ok {
		return
	}
	// Slack takes either one credential or the whole app's set, so an absent
	// identifier revokes every credential rather than none.
	if err := h.Messages.DeleteExternalAuthToken(r.Context(), principal.WorkspaceID, principal.UserID, appID, fields["external_token_id"]); err != nil {
		writeError(w, mapServiceError(err, "token_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// appCredentialRequest resolves which app the caller speaks for. Slack asks for
// no scope here: the app's own token is the authority. A credential that
// carries an app speaks for that app and no other, so an app_id argument cannot
// widen it: an app that could name another app could read its secrets. A token
// that carries no app may name only an app its holder owns, and any other app
// answers as a missing credential, so the call reveals nothing about it.
func (h Handler) appCredentialRequest(w http.ResponseWriter, r *http.Request) (auth.Principal, domain.AppID, map[string]string, bool) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return auth.Principal{}, "", nil, false
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return auth.Principal{}, "", nil, false
	}
	if principal.AppID != "" {
		return principal, principal.AppID, fields, true
	}
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	if appID == "" {
		writeError(w, "invalid_arguments")
		return auth.Principal{}, "", nil, false
	}
	if _, _, err := h.Messages.GetDeveloperApp(r.Context(), principal.WorkspaceID, principal.UserID, appID); err != nil {
		writeError(w, mapServiceError(err, "token_not_found"))
		return auth.Principal{}, "", nil, false
	}
	return principal, appID, fields, true
}

// These reports have no additional scope requirement. Their app is always
// the authenticated installation, never an app_id selected by the caller.
func (h Handler) connectionPrincipal(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return auth.Principal{}, false
	}
	if principal.AppID == "" {
		writeError(w, "app_not_found")
		return auth.Principal{}, false
	}
	return principal, true
}

func (h Handler) appsUserConnectionBulkUpdate(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.connectionPrincipal(w, r)
	if !ok {
		return
	}
	fields, err := decodeArguments(w, r, func(name string, value json.RawMessage) (string, error) {
		if name == "connected_user_ids" || name == "disconnected_user_ids" {
			return normalizeJSONListField(value)
		}
		return normalizeJSONField(name, value)
	})
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	connected := parseIDList[domain.UserID](fields["connected_user_ids"])
	disconnected := parseIDList[domain.UserID](fields["disconnected_user_ids"])
	if _, sent := fields["connected_user_ids"]; sent && len(connected) == 0 {
		writeError(w, "invalid_arguments")
		return
	}
	if _, sent := fields["disconnected_user_ids"]; sent && len(disconnected) == 0 {
		writeError(w, "invalid_arguments")
		return
	}
	result, err := h.Messages.BulkUpdateUserAppConnections(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, connected, disconnected)
	if errors.Is(err, store.ErrInvalidArgument) {
		writeError(w, "invalid_arguments")
		return
	}
	if err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	failures := make([]map[string]any, 0, len(result.Missing))
	for _, id := range result.Missing {
		failures = append(failures, map[string]any{"user_id": id, "error": "user_not_found"})
	}
	if result.Changed == nil {
		result.Changed = []domain.UserID{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "changed_user_ids": result.Changed, "failures": failures})
}

// apps.user.connection.update records an app's report that a member is
// connected to it or disconnected: user_id and status, both required by the
// SDKs. Both used to be ignored, so a "disconnected" report about somebody was
// recorded as the caller refreshing their own connection.
func (h Handler) appsUserConnectionUpdate(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.connectionPrincipal(w, r)
	if !ok {
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	appID := principal.AppID
	target := domain.UserID(strings.TrimSpace(fields["user_id"]))
	status := domain.AppUserConnection(strings.ToLower(strings.TrimSpace(fields["status"])))
	if target == "" || !status.Valid() {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.UpdateUserAppConnection(r.Context(), principal.WorkspaceID, principal.UserID, appID, target, status); err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// assistant.search.info reports what an assistant may search here, and
// assistant.search.context answers the messages it may quote. The context is
// the member's own search, so an assistant answering on somebody's behalf sees
// what they see and no more.
func (h Handler) assistantSearchInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeSearchRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if _, err := decodeFields(w, r); err != nil {
		writeDecodeError(w, err)
		return
	}
	availability, err := h.Messages.AssistantSearchAvailability(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "enabled": availability.Enabled, "searchable_sources": availability.SearchableSources,
	})
}

func (h Handler) assistantSearchContext(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeSearchRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	query := strings.TrimSpace(fields["query"])
	if query == "" {
		writeError(w, "invalid_arguments")
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_cursor")
	if err != nil {
		writeError(w, err.Error())
		return
	}
	if h.Limiter != nil {
		if wait, limited := h.Limiter.takeAssistantSearch(r.Context(), principal); limited {
			writeRateLimited(w, wait)
			return
		}
	}
	page, err := h.Messages.AssistantSearchContext(r.Context(), principal.WorkspaceID, principal.UserID, query, request)
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	results := make([]map[string]any, 0, len(page.Messages))
	for _, message := range page.Messages {
		results = append(results, map[string]any{
			"author_user_id": string(message.AuthorID),
			"channel_id":     string(message.Conversation),
			"content":        message.Text,
			"message_ts":     slackTimestamp(message.CreatedAt),
			"is_author_bot":  message.AppID != "",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": map[string]any{"messages": results},
		"response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}})
}

// admin.audit.anomaly.allow.getItem and updateItem govern what audit does not
// flag. A workspace that has set nothing answers an empty list rather than a
// not-found: an empty allow list is the state a workspace starts in.
func (h Handler) adminAuditAnomalyAllowGetItem(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAuditLogsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if _, err := decodeFields(w, r); err != nil {
		writeDecodeError(w, err)
		return
	}
	value, err := h.Messages.AdminAnomalyAllowList(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "anomaly_allow_updated_item": anomalyAllowListResponse(value)})
}

func (h Handler) adminAuditAnomalyAllowUpdateItem(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAuditLogsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	addresses := parseIDList[string](fields["ip_addresses"])
	reasons := parseIDList[string](fields["reasons"])
	value, err := h.Messages.AdminSetAnomalyAllowList(r.Context(), principal.WorkspaceID, principal.UserID, addresses, reasons)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "anomaly_allow_updated_item": anomalyAllowListResponse(value)})
}

func anomalyAllowListResponse(value domain.AnomalyAllowList) map[string]any {
	return map[string]any{"ips": value.IPAddresses, "reasons": value.Reasons}
}

// team.billing.info reports which plan the workspace is on. A workspace on the
// free plan reports an empty plan, which is what Slack reports for one.
func (h Handler) teamBillingInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeTeamRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if _, err := decodeFields(w, r); err != nil {
		writeDecodeError(w, err)
		return
	}
	plan, err := h.Messages.TeamBillingInfo(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "plan": string(plan)})
}

// admin.users.unsupportedVersions.export and
// functions.workflows.steps.responses.export ask for a report to be built and
// sent. Slack acknowledges the request rather than answering the report, so
// both answer ok once the request is recorded in the workspace journal - which
// is what makes the request auditable rather than merely accepted.
func (h Handler) adminUsersUnsupportedVersionsExport(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	endOfSupport, endErr := optionalEpochSeconds(fields["date_end_of_support"])
	sessionsStarted, startErr := optionalEpochSeconds(fields["date_sessions_started"])
	if endErr != nil || startErr != nil {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.AdminRequestExport(r.Context(), principal.WorkspaceID, principal.UserID, "unsupported_versions", map[string]int64{
		"date_end_of_support": endOfSupport, "date_sessions_started": sessionsStarted,
	}); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) functionsWorkflowsStepsResponsesExport(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeWorkflowStepsExecute)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	workflowID := strings.TrimSpace(fields["workflow_id"])
	stepID := strings.TrimSpace(fields["step_id"])
	if workflowID == "" || stepID == "" {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.RequestWorkflowStepResponsesExport(r.Context(), principal.WorkspaceID, principal.UserID,
		domain.WorkflowID(workflowID), stepID); err != nil {
		writeError(w, mapServiceError(err, "workflow_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// optionalEpochSeconds reads an absent argument as no bound rather than as the
// beginning of 1970.
func optionalEpochSeconds(value string) (int64, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0, nil
	}
	seconds, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || seconds < 0 {
		return 0, errors.New("invalid_arguments")
	}
	return seconds, nil
}

// admin.analytics.getFile answers a gzipped stream of JSON lines, which is what
// Slack answers: the file is meant to be piped to a store, not parsed out of a
// JSON envelope. admin.analytics.messages.activity and .metadata answer the
// same rows as JSON, for a caller reading a day rather than archiving it.
func (h Handler) adminAnalyticsGetFile(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.analyticsRequest(w, r)
	if !ok {
		return
	}
	kind := domain.AnalyticsKind(strings.TrimSpace(fields["type"]))
	day, dayErr := analyticsDay(fields["date"])
	if !kind.Valid() || dayErr != nil {
		writeError(w, "invalid_arguments")
		return
	}
	// metadata_only describes the fields without reading anybody's day, so it
	// answers JSON rather than a stream that would hold one line of schema.
	if metadataOnly, err := parseBoolField(fields["metadata_only"]); err != nil {
		writeError(w, "invalid_arguments")
		return
	} else if metadataOnly {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "fields": analyticsFieldDescriptions(kind)})
		return
	}
	rows, err := h.Messages.AdminAnalytics(r.Context(), principal.WorkspaceID, principal.UserID, kind, day)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", string(kind)+"-"+domain.AnalyticsDate(day)+".json.gz"))
	w.WriteHeader(http.StatusOK)
	compressor := gzip.NewWriter(w)
	encoder := json.NewEncoder(compressor)
	for _, row := range rows {
		if err := encoder.Encode(analyticsRowResponse(row)); err != nil {
			// The status line is already out, so the only honest signal left is
			// to stop writing: a truncated gzip stream fails the reader's
			// checksum rather than passing off a short day as a whole one.
			return
		}
	}
	compressor.Close()
}

func (h Handler) adminAnalyticsMessagesActivity(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.analyticsRequest(w, r)
	if !ok {
		return
	}
	day, err := analyticsDay(fields["date"])
	if err != nil {
		writeError(w, "invalid_arguments")
		return
	}
	rows, err := h.Messages.AdminAnalytics(r.Context(), principal.WorkspaceID, principal.UserID, domain.AnalyticsConversations, day)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	values := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		values = append(values, analyticsRowResponse(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "activity": values})
}

func (h Handler) adminAnalyticsMessagesMetadata(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.analyticsRequest(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "fields": analyticsFieldDescriptions(domain.AnalyticsConversations)})
}

func (h Handler) analyticsRequest(w http.ResponseWriter, r *http.Request) (auth.Principal, map[string]string, bool) {
	principal, err := h.authenticate(r, auth.ScopeAdminAnalyticsRead)
	if err != nil {
		writeAuthError(w, err)
		return auth.Principal{}, nil, false
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return auth.Principal{}, nil, false
	}
	return principal, fields, true
}

// analyticsDay reads Slack's YYYY-MM-DD argument. An absent date means
// yesterday, which is the most recent whole day there is.
func analyticsDay(value string) (time.Time, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return time.Now().UTC().AddDate(0, 0, -1).Truncate(24 * time.Hour), nil
	}
	day, err := domain.ParseAnalyticsDate(trimmed)
	if err != nil {
		return time.Time{}, err
	}
	return day.UTC(), nil
}

func analyticsRowResponse(row domain.AnalyticsRow) map[string]any {
	value := map[string]any{
		"date":            row.Date,
		"messages_posted": row.MessagesPosted,
	}
	if row.Kind == domain.AnalyticsMember {
		value["user_id"] = row.EntityID
		value["user_name"] = row.Name
		value["reactions_added"] = row.ReactionsAdded
		value["is_active"] = row.IsActive
		return value
	}
	value["channel_id"] = row.EntityID
	value["channel_name"] = row.Name
	value["member_count"] = row.MemberCount
	return value
}

// analyticsFieldDescriptions names what each column of a file holds. Slack
// answers this so a reader can build a table before it downloads a day.
func analyticsFieldDescriptions(kind domain.AnalyticsKind) []map[string]any {
	shared := []map[string]any{
		{"name": "date", "type": "string", "description": "The day these counts cover, as YYYY-MM-DD."},
		{"name": "messages_posted", "type": "integer", "description": "Messages posted on that day."},
	}
	if kind == domain.AnalyticsMember {
		return append(shared,
			map[string]any{"name": "user_id", "type": "string", "description": "The member these counts describe."},
			map[string]any{"name": "user_name", "type": "string", "description": "That member's name."},
			map[string]any{"name": "reactions_added", "type": "integer", "description": "Reactions the member added on that day."},
			map[string]any{"name": "is_active", "type": "boolean", "description": "Whether the membership was active."},
		)
	}
	return append(shared,
		map[string]any{"name": "channel_id", "type": "string", "description": "The channel these counts describe."},
		map[string]any{"name": "channel_name", "type": "string", "description": "That channel's name."},
		map[string]any{"name": "member_count", "type": "integer", "description": "Members the channel held when the file was built."},
	)
}

// apps.activities.list reports one app's own activity log, and
// admin.apps.activities.list reports any app's to an administrator. The app's
// own read takes the app from the credential rather than an argument: an app
// that could name another app's identifier could read its log.
func (h Handler) appsActivitiesList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeHostingRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if principal.AppID == "" || isBotPrincipal(principal) {
		writeError(w, "not_allowed_token_type")
		return
	}
	filter, request, ok := appActivityArguments(w, r)
	if !ok {
		return
	}
	if filter.AppID == "" {
		writeError(w, "invalid_arguments")
		return
	}
	if filter.AppID != principal.AppID {
		writeError(w, "app_not_found")
		return
	}
	page, err := h.Messages.AppActivities(r.Context(), principal.WorkspaceID, principal.AppID, filter, request)
	if err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	writeActivityPage(w, page)
}

func (h Handler) adminAppsActivitiesList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminAppsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	filter, request, ok := appActivityArguments(w, r)
	if !ok {
		return
	}
	page, err := h.Messages.AdminAppActivities(r.Context(), principal.WorkspaceID, principal.UserID, filter, request)
	if err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	writeActivityPage(w, page)
}

// appActivityArguments reads the filter both activity reads accept. A level the
// platform does not emit is refused rather than ignored: ignoring it would
// answer every entry to a caller that asked for a narrow set.
func appActivityArguments(w http.ResponseWriter, r *http.Request) (domain.AppActivityFilter, domain.PageRequest, bool) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return domain.AppActivityFilter{}, domain.PageRequest{}, false
	}
	filter := domain.AppActivityFilter{
		AppID:         domain.AppID(strings.TrimSpace(fields["app_id"])),
		ComponentType: strings.TrimSpace(fields["component_type"]),
		ComponentID:   strings.TrimSpace(fields["component_id"]),
		Source:        strings.TrimSpace(fields["source"]),
		TraceID:       strings.TrimSpace(fields["trace_id"]),
	}
	if level := strings.TrimSpace(fields["min_log_level"]); level != "" {
		filter.MinLevel = domain.ActivityLevel(level)
		if !filter.MinLevel.Valid() {
			writeError(w, "invalid_arguments")
			return domain.AppActivityFilter{}, domain.PageRequest{}, false
		}
	}
	for _, bound := range []struct {
		name  string
		apply func(time.Time)
	}{
		{"min_date_created", func(value time.Time) { filter.MinCreatedAt = value }},
		{"max_date_created", func(value time.Time) { filter.MaxCreatedAt = value }},
	} {
		raw := strings.TrimSpace(fields[bound.name])
		if raw == "" {
			continue
		}
		seconds, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || seconds < 0 {
			writeError(w, "invalid_arguments")
			return domain.AppActivityFilter{}, domain.PageRequest{}, false
		}
		bound.apply(time.Unix(seconds, 0).UTC())
	}
	request, err := decodeListRequestFields(fields, "invalid_cursor")
	if err != nil {
		writeError(w, err.Error())
		return domain.AppActivityFilter{}, domain.PageRequest{}, false
	}
	return filter, request, true
}

func writeActivityPage(w http.ResponseWriter, page domain.AppActivityPage) {
	activities := make([]map[string]any, 0, len(page.Activities))
	for _, activity := range page.Activities {
		activities = append(activities, map[string]any{
			"app_id":         string(activity.AppID),
			"component_type": activity.ComponentType,
			"component_id":   activity.ComponentID,
			"level":          string(activity.Level),
			"event_type":     activity.EventType,
			"source":         activity.Source,
			"message":        activity.Message,
			"trace_id":       activity.TraceID,
			"created":        activity.CreatedAt.UTC().UnixMilli(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "activities": activities,
		"response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}})
}

// admin.conversations.lookup finds channels that have gone quiet or stayed
// small. A filter the caller leaves out is not applied, so a lookup naming
// nothing answers every channel rather than none.
func (h Handler) adminConversationsLookup(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	lookup := domain.ConversationLookup{TeamIDs: parseIDList[domain.WorkspaceID](fields["team_ids"])}
	if before := strings.TrimSpace(fields["last_message_activity_before"]); before != "" {
		seconds, parseErr := strconv.ParseInt(before, 10, 64)
		if parseErr != nil || seconds < 0 {
			writeError(w, "invalid_arguments")
			return
		}
		lookup.LastMessageActivityBefore = time.Unix(seconds, 0).UTC()
	}
	if maximum := strings.TrimSpace(fields["max_member_count"]); maximum != "" {
		count, parseErr := strconv.Atoi(maximum)
		if parseErr != nil || count < 0 {
			writeError(w, "invalid_arguments")
			return
		}
		lookup.MaxMemberCount = count
	}
	request, err := decodeListRequestFields(fields, "invalid_cursor")
	if err != nil {
		writeError(w, err.Error())
		return
	}
	page, err := h.Messages.AdminLookupConversations(r.Context(), principal.WorkspaceID, principal.UserID, lookup, request)
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	ids := make([]string, 0, len(page.Conversations))
	for _, conversation := range page.Conversations {
		ids = append(ids, string(conversation.ID))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channels": ids,
		"response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}})
}

// admin.conversations.bulkMove reassigns channels to another workspace. Every
// channel is checked before one moves, so a request naming a channel that is
// not here moves nothing.
func (h Handler) adminConversationsBulkMove(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	ids := parseIDList[domain.ConversationID](fields["channel_ids"])
	target := domain.WorkspaceID(strings.TrimSpace(fields["target_team_id"]))
	if len(ids) == 0 || target == "" {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.AdminBulkMoveConversations(r.Context(), principal.WorkspaceID, principal.UserID, ids, target); err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// admin.conversations.bulkSetExcludeFromSlackAi keeps channels in or out of the
// workspace's generative features.
func (h Handler) adminConversationsBulkSetExcludeFromAI(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	ids := parseIDList[domain.ConversationID](fields["channel_ids"])
	excluded, err := parseBoolField(fields["exclude_from_slack_ai_value"])
	if len(ids) == 0 || err != nil {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.AdminSetConversationsExcludedFromAI(r.Context(), principal.WorkspaceID, principal.UserID, ids, excluded); err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// admin.conversations.linkObjects and unlinkObjects tie a channel to external
// records and cut every tie again.
func (h Handler) adminConversationsLinkObjects(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	id := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	orgID := strings.TrimSpace(fields["salesforce_org_id"])
	records := parseIDList[string](fields["record_id"])
	if id == "" || orgID == "" || len(records) == 0 {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.AdminLinkConversationObjects(r.Context(), principal.WorkspaceID, principal.UserID, id, orgID, records); err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminConversationsUnlinkObjects(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// The published clients send one channel and the name it takes once it is
	// no longer linked; both are required.
	id := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	newName := strings.TrimSpace(fields["new_name"])
	if id == "" || newName == "" {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.AdminUnlinkConversationObjects(r.Context(), principal.WorkspaceID, principal.UserID, id, newName); err != nil {
		writeError(w, mapServiceErrorExists(err, "channel_not_found", "name_taken"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// admin.conversations.createForObjects creates a channel already linked to an
// external record. A link that cannot be stored leaves no channel behind: a
// half-made channel is worse than none, because nobody would know it is not
// linked.
//
// The published client sends the record (object_id), its organisation
// (salesforce_org_id) and invite_object_team, and no channel name or
// visibility. Slack names the channel after the record, which lives in
// Salesforce; this deployment has no Salesforce record to read, so the channel
// is a public one named after the record id, and there is no record team to
// invite (see the compatibility ledger).
func (h Handler) adminConversationsCreateForObjects(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	orgID := strings.TrimSpace(fields["salesforce_org_id"])
	recordID := strings.TrimSpace(fields["object_id"])
	if _, err := parseBoolField(fields["invite_object_team"]); orgID == "" || recordID == "" || err != nil {
		writeError(w, "invalid_arguments")
		return
	}
	conversation, err := h.Messages.AdminCreateConversationForObjects(r.Context(), principal.WorkspaceID, principal.UserID, recordID, orgID, recordID, false)
	if err != nil {
		writeError(w, mapServiceErrorExists(err, "channel_not_found", "name_taken"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel_id": string(conversation.ID)})
}

// admin.apps.config.lookup and set decide what an installed app may reach and
// whose credentials its steps run under. An app nobody has configured answers
// the defaults rather than being left out of the reply.
func (h Handler) adminAppsConfigLookup(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminAppsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	appIDs := parseIDList[domain.AppID](fields["app_ids"])
	if len(appIDs) == 0 {
		writeError(w, "invalid_arguments")
		return
	}
	configs, err := h.Messages.AdminAppConfigs(r.Context(), principal.WorkspaceID, principal.UserID, appIDs)
	if err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	values := make([]map[string]any, 0, len(configs))
	for _, config := range configs {
		values = append(values, appConfigResponse(config))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "configs": values})
}

func (h Handler) adminAppsConfigSet(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminAppsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	// Slack leaves the strategy out to mean "keep the default", so an absent
	// argument is the default rather than a refusal.
	strategy := domain.WorkflowAuthStrategy(strings.TrimSpace(fields["workflow_auth_strategy"]))
	if strategy == "" {
		strategy = domain.WorkflowAuthBuilderChoice
	}
	if appID == "" || !strategy.Valid() {
		writeError(w, "invalid_arguments")
		return
	}
	urls, emails, err := domainRestrictions(fields["domain_restrictions"])
	if err != nil {
		writeError(w, "invalid_arguments")
		return
	}
	config, err := h.Messages.AdminSetAppConfig(r.Context(), principal.WorkspaceID, principal.UserID, domain.AppConfig{
		AppID: appID, DomainURLs: urls, DomainEmails: emails, WorkflowAuthStrategy: strategy,
	})
	if err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": appConfigResponse(config)})
}

// admin.apps.clearResolution undoes an approval decision. The app becomes
// undecided again, which is not the same as restricted: an undecided app is one
// an administrator has yet to judge.
func (h Handler) adminAppsClearResolution(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminAppsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	if appID == "" {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.AdminClearAppResolution(r.Context(), principal.WorkspaceID, principal.UserID, appID); err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// domainRestrictions reads Slack's nested JSON argument. An absent argument
// restricts nothing, which is not the same as restricting to an empty list.
func domainRestrictions(value string) ([]string, []string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return []string{}, []string{}, nil
	}
	var decoded struct {
		URLs   []string `json:"urls"`
		Emails []string `json:"emails"`
	}
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return nil, nil, err
	}
	if decoded.URLs == nil {
		decoded.URLs = []string{}
	}
	if decoded.Emails == nil {
		decoded.Emails = []string{}
	}
	return decoded.URLs, decoded.Emails, nil
}

func appConfigResponse(config domain.AppConfig) map[string]any {
	return map[string]any{
		"app_id": string(config.AppID),
		"domain_restrictions": map[string]any{
			"urls":   config.DomainURLs,
			"emails": config.DomainEmails,
		},
		"workflow_auth_strategy": string(config.WorkflowAuthStrategy),
	}
}

// admin.functions.permissions.lookup, admin.workflows.permissions.lookup and
// admin.workflows.triggers.types.permissions.lookup report who may run an
// automation. A resource with no stored permission answers the default rather
// than being left out, so the caller learns the effective answer for every
// identifier it named instead of having to infer it from an absence.
func (h Handler) adminFunctionsPermissionsLookup(w http.ResponseWriter, r *http.Request) {
	h.lookupAutomationPermissions(w, r, "function_ids", func(ctx context.Context, workspace domain.WorkspaceID, actor domain.UserID, ids []string) ([]domain.AutomationPermission, error) {
		return h.Messages.AdminFunctionPermissions(ctx, workspace, actor, ids)
	})
}

func (h Handler) adminWorkflowsPermissionsLookup(w http.ResponseWriter, r *http.Request) {
	h.lookupAutomationPermissions(w, r, "workflow_ids", func(ctx context.Context, workspace domain.WorkspaceID, actor domain.UserID, ids []string) ([]domain.AutomationPermission, error) {
		workflows := make([]domain.WorkflowID, 0, len(ids))
		for _, id := range ids {
			workflows = append(workflows, domain.WorkflowID(id))
		}
		return h.Messages.AdminWorkflowPermissions(ctx, workspace, actor, workflows)
	})
}

func (h Handler) lookupAutomationPermissions(w http.ResponseWriter, r *http.Request, field string, read func(context.Context, domain.WorkspaceID, domain.UserID, []string) ([]domain.AutomationPermission, error)) {
	principal, err := h.authenticate(r, auth.ScopeAdminWorkflowsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	ids := parseIDList[string](fields[field])
	if len(ids) == 0 {
		writeError(w, "invalid_arguments")
		return
	}
	values, err := read(r.Context(), principal.WorkspaceID, principal.UserID, ids)
	if err != nil {
		writeError(w, mapServiceError(err, "workflow_not_found"))
		return
	}
	permissions := make(map[string]any, len(values))
	for _, value := range values {
		permissions[value.ResourceID] = automationPermissionResponse(value)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "permissions": permissions})
}

func (h Handler) adminWorkflowsTriggerTypePermissionsLookup(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminWorkflowsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	kind := domain.WorkflowTriggerType(strings.TrimSpace(fields["trigger_type_id"]))
	if !kind.Valid() {
		writeError(w, "invalid_arguments")
		return
	}
	value, err := h.Messages.AdminTriggerTypePermission(r.Context(), principal.WorkspaceID, principal.UserID, kind)
	if err != nil {
		writeError(w, mapServiceError(err, "workflow_not_found"))
		return
	}
	response := automationPermissionResponse(value)
	response["ok"] = true
	writeJSON(w, http.StatusOK, response)
}

func (h Handler) adminFunctionsPermissionsSet(w http.ResponseWriter, r *http.Request) {
	h.setAutomationPermission(w, r, "function_id",
		func(fields map[string]string) bool { return strings.TrimSpace(fields["function_id"]) != "" },
		func(ctx context.Context, workspace domain.WorkspaceID, actor domain.UserID, fields map[string]string, value domain.AutomationPermission) (domain.AutomationPermission, error) {
			return h.Messages.AdminSetFunctionPermission(ctx, workspace, actor, strings.TrimSpace(fields["function_id"]), value)
		})
}

func (h Handler) adminWorkflowsTriggerTypePermissionsSet(w http.ResponseWriter, r *http.Request) {
	h.setAutomationPermission(w, r, "trigger_type_id",
		func(fields map[string]string) bool {
			return domain.WorkflowTriggerType(strings.TrimSpace(fields["trigger_type_id"])).Valid()
		},
		func(ctx context.Context, workspace domain.WorkspaceID, actor domain.UserID, fields map[string]string, value domain.AutomationPermission) (domain.AutomationPermission, error) {
			return h.Messages.AdminSetTriggerTypePermission(ctx, workspace, actor, domain.WorkflowTriggerType(strings.TrimSpace(fields["trigger_type_id"])), value)
		})
}

// setAutomationPermission checks the resource identifier before it reaches the
// service, so a request naming no resource answers invalid_arguments rather
// than the service's own name for a malformed automation.
func (h Handler) setAutomationPermission(w http.ResponseWriter, r *http.Request, _ string, valid func(map[string]string) bool, write func(context.Context, domain.WorkspaceID, domain.UserID, map[string]string, domain.AutomationPermission) (domain.AutomationPermission, error)) {
	principal, err := h.authenticate(r, auth.ScopeAdminWorkflowsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// Slack names this argument visibility on the set methods and reports it as
	// permission_type on the lookups. Accepting both spellings here keeps a
	// caller from having to know which surface it is on.
	visibility := domain.PermissionType(strings.TrimSpace(fields["visibility"]))
	if visibility == "" {
		visibility = domain.PermissionType(strings.TrimSpace(fields["permission_type"]))
	}
	if !visibility.SettableBy() || !valid(fields) {
		writeError(w, "invalid_arguments")
		return
	}
	value := domain.AutomationPermission{
		PermissionType: visibility,
		UserIDs:        parseIDList[domain.UserID](fields["user_ids"]),
		ChannelIDs:     parseIDList[domain.ConversationID](fields["channel_ids"]),
		TeamIDs:        parseIDList[domain.WorkspaceID](fields["team_ids"]),
		OrgIDs:         parseIDList[string](fields["org_ids"]),
	}
	// named_entities that names nobody would open the resource to nobody while
	// reading as a narrowing, so Slack refuses it and so does this.
	if visibility == domain.PermissionNamedEntities && len(value.UserIDs)+len(value.ChannelIDs)+len(value.TeamIDs)+len(value.OrgIDs) == 0 {
		writeError(w, "invalid_arguments")
		return
	}
	stored, err := write(r.Context(), principal.WorkspaceID, principal.UserID, fields, value)
	if err != nil {
		writeError(w, mapServiceError(err, "workflow_not_found"))
		return
	}
	response := automationPermissionResponse(stored)
	response["ok"] = true
	writeJSON(w, http.StatusOK, response)
}

func automationPermissionResponse(value domain.AutomationPermission) map[string]any {
	userIDs := make([]string, 0, len(value.UserIDs))
	for _, id := range value.UserIDs {
		userIDs = append(userIDs, string(id))
	}
	return map[string]any{"permission_type": string(value.PermissionType), "user_ids": userIDs}
}

// admin.barriers.create, update, delete and list govern who may reach whom.
// Slack requires a barrier to restrict every subject it declares - direct
// messages, group direct messages and calls - so a request naming a subset is
// refused rather than stored as a barrier that stops only some of them.
func (h Handler) adminBarriersCreate(w http.ResponseWriter, r *http.Request) {
	h.writeBarrier(w, r, true)
}

func (h Handler) adminBarriersUpdate(w http.ResponseWriter, r *http.Request) {
	h.writeBarrier(w, r, false)
}

func (h Handler) writeBarrier(w http.ResponseWriter, r *http.Request, creating bool) {
	principal, err := h.authenticate(r, auth.ScopeAdminBarriersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	primary := domain.UserGroupID(strings.TrimSpace(fields["primary_usergroup_id"]))
	barrieredFrom := parseIDList[domain.UserGroupID](fields["barriered_from_usergroup_ids"])
	subjects := parseIDList[domain.BarrierSubject](fields["restricted_subjects"])
	id := domain.BarrierID(strings.TrimSpace(fields["barrier_id"]))
	if primary == "" || len(barrieredFrom) == 0 || !domain.ValidBarrierSubjects(subjects) || (!creating && id == "") {
		writeError(w, "invalid_arguments")
		return
	}
	change := h.Messages.AdminUpdateBarrier
	if creating {
		change = func(ctx context.Context, workspace domain.WorkspaceID, actor domain.UserID, _ domain.BarrierID, primary domain.UserGroupID, from []domain.UserGroupID, subjects []domain.BarrierSubject) (domain.InformationBarrier, error) {
			return h.Messages.AdminCreateBarrier(ctx, workspace, actor, primary, from, subjects)
		}
	}
	barrier, err := change(r.Context(), principal.WorkspaceID, principal.UserID, id, primary, barrieredFrom, subjects)
	if err != nil {
		writeError(w, mapServiceError(err, "barrier_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "barrier": barrierResponse(barrier)})
}

func (h Handler) adminBarriersDelete(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminBarriersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	id := domain.BarrierID(strings.TrimSpace(fields["barrier_id"]))
	if id == "" {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.AdminDeleteBarrier(r.Context(), principal.WorkspaceID, principal.UserID, id); err != nil {
		writeError(w, mapServiceError(err, "barrier_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminBarriersList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminBarriersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_cursor")
	if err != nil {
		writeError(w, err.Error())
		return
	}
	page, err := h.Messages.AdminBarriers(r.Context(), principal.WorkspaceID, principal.UserID, request)
	if err != nil {
		writeError(w, mapServiceError(err, "barrier_not_found"))
		return
	}
	barriers := make([]map[string]any, 0, len(page.Barriers))
	for _, barrier := range page.Barriers {
		barriers = append(barriers, barrierResponse(barrier))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "barriers": barriers,
		"response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}})
}

func barrierResponse(barrier domain.InformationBarrier) map[string]any {
	barrieredFrom := make([]string, 0, len(barrier.BarrieredFromIDs))
	for _, group := range barrier.BarrieredFromIDs {
		barrieredFrom = append(barrieredFrom, string(group))
	}
	subjects := make([]string, 0, len(barrier.Subjects))
	for _, subject := range barrier.Subjects {
		subjects = append(subjects, string(subject))
	}
	return map[string]any{
		"id":                        string(barrier.ID),
		"primary_usergroup":         string(barrier.PrimaryGroupID),
		"barriered_from_usergroups": barrieredFrom,
		"restricted_subjects":       subjects,
		"date_update":               barrier.UpdatedAt.UTC().Unix(),
	}
}

// admin.users.session.setSettings, getSettings and clearSettings govern how
// long the named members stay signed in. Slack refuses a duration under eight
// hours, and so does this: a duration that silently became the floor would tell
// the administrator something untrue.
func (h Handler) adminUsersSessionSetSettings(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	targets := parseIDList[domain.UserID](fields["user_ids"])
	if len(targets) == 0 {
		writeError(w, "invalid_arguments")
		return
	}
	duration, err := sessionSettingsDuration(fields["duration"])
	if err != nil {
		writeError(w, err.Error())
		return
	}
	flags, err := parseBoolFields(fields, "desktop_app_browser_quit", "mobile_device_check")
	if err != nil {
		writeError(w, "invalid_arguments")
		return
	}
	settings := domain.SessionSettings{Duration: duration, DesktopAppBrowserQuit: flags[0], MobileDeviceCheck: flags[1]}
	if err := h.Messages.AdminSetSessionSettings(r.Context(), principal.WorkspaceID, principal.UserID, targets, settings); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminUsersSessionClearSettings(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	targets := parseIDList[domain.UserID](fields["user_ids"])
	if len(targets) == 0 {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.AdminClearSessionSettings(r.Context(), principal.WorkspaceID, principal.UserID, targets); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// adminUsersSessionGetSettings answers the members who carry settings and,
// separately, the ones who carry none. A member on the workspace default is not
// a member with zeroed settings, and reporting them as one would read as an
// eight-second session rather than as no override.
func (h Handler) adminUsersSessionGetSettings(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	targets := parseIDList[domain.UserID](fields["user_ids"])
	if len(targets) == 0 {
		writeError(w, "invalid_arguments")
		return
	}
	settings, err := h.Messages.AdminSessionSettings(r.Context(), principal.WorkspaceID, principal.UserID, targets)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	applied := make(map[domain.UserID]struct{}, len(settings))
	values := make([]map[string]any, 0, len(settings))
	for _, value := range settings {
		applied[value.UserID] = struct{}{}
		values = append(values, map[string]any{
			"user_id":                  string(value.UserID),
			"duration":                 int64(value.Duration),
			"desktop_app_browser_quit": value.DesktopAppBrowserQuit,
			"mobile_device_check":      value.MobileDeviceCheck,
		})
	}
	none := make([]string, 0, len(targets))
	for _, target := range targets {
		if _, ok := applied[target]; !ok {
			none = append(none, string(target))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session_settings": values, "no_settings_applied": none})
}

// sessionSettingsDuration reads Slack's duration in seconds. An absent duration
// means the workspace default; anything above zero and under eight hours is
// refused rather than rounded up.
func sessionSettingsDuration(value string) (domain.SessionDuration, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0, nil
	}
	seconds, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || seconds < 0 {
		return 0, errors.New("invalid_arguments")
	}
	duration := domain.SessionDuration(seconds)
	if !duration.Valid() {
		return 0, errors.New("invalid_arguments")
	}
	return duration, nil
}

// admin.auth.policy.assignEntities and admin.auth.policy.removeEntities put
// members under an authentication policy and take them back out. Slack names
// one policy and one entity type, and this deployment refuses any other, so a
// caller learns at once rather than storing a policy nothing enforces.
func (h Handler) adminAuthPolicyAssignEntities(w http.ResponseWriter, r *http.Request) {
	h.changeAuthPolicyEntities(w, r, true)
}

func (h Handler) adminAuthPolicyRemoveEntities(w http.ResponseWriter, r *http.Request) {
	h.changeAuthPolicyEntities(w, r, false)
}

func (h Handler) changeAuthPolicyEntities(w http.ResponseWriter, r *http.Request, adding bool) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	policy, kind, entityIDs, ok := authPolicyArguments(fields)
	if !ok {
		writeError(w, "invalid_arguments")
		return
	}
	change := h.Messages.AdminRemoveAuthPolicyEntities
	if adding {
		change = h.Messages.AdminAssignAuthPolicy
	}
	if err := change(r.Context(), principal.WorkspaceID, principal.UserID, policy, kind, entityIDs); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// admin.auth.policy.getEntities reports who one policy applies to. Slack
// answers the running total alongside the page, so a caller reading the first
// page learns how many there are without walking every one of them.
func (h Handler) adminAuthPolicyGetEntities(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	policy := domain.AuthPolicyName(strings.TrimSpace(fields["policy_name"]))
	kind := authPolicyEntityType(fields["entity_type"])
	if !policy.Valid() || !kind.Valid() {
		writeError(w, "invalid_arguments")
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_cursor")
	if err != nil {
		writeError(w, err.Error())
		return
	}
	page, err := h.Messages.AdminAuthPolicyEntities(r.Context(), principal.WorkspaceID, principal.UserID, policy, kind, request)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	entities := make([]map[string]any, 0, len(page.Entities))
	for _, entity := range page.Entities {
		entities = append(entities, map[string]any{
			"entity_id":   entity.EntityID,
			"entity_type": string(entity.EntityType),
			"date_add":    entity.CreatedAt.UTC().Unix(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "entities": entities,
		"entity_total_count": page.TotalCount,
		"response_metadata":  map[string]string{"next_cursor": string(page.NextCursor)}})
}

func authPolicyArguments(fields map[string]string) (domain.AuthPolicyName, domain.PolicyEntityType, []string, bool) {
	policy := domain.AuthPolicyName(strings.TrimSpace(fields["policy_name"]))
	kind := authPolicyEntityType(fields["entity_type"])
	entityIDs := parseIDList[string](fields["entity_ids"])
	return policy, kind, entityIDs, policy.Valid() && kind.Valid() && len(entityIDs) > 0
}

// authPolicyEntityType folds the case Slack documents in upper case, because a
// caller sending "user" means the member and nothing else.
func authPolicyEntityType(value string) domain.PolicyEntityType {
	return domain.PolicyEntityType(strings.ToUpper(strings.TrimSpace(value)))
}

// admin.roles.addAssignments and admin.roles.removeAssignments give and take a
// system role. Slack scopes a role to one entity, so the caller names both the
// entities and the members, and the server writes the cross product.
func (h Handler) adminRolesAddAssignments(w http.ResponseWriter, r *http.Request) {
	h.changeRoleAssignments(w, r, true)
}

func (h Handler) adminRolesRemoveAssignments(w http.ResponseWriter, r *http.Request) {
	h.changeRoleAssignments(w, r, false)
}

func (h Handler) changeRoleAssignments(w http.ResponseWriter, r *http.Request, adding bool) {
	principal, err := h.authenticate(r, auth.ScopeAdminRolesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	roleID := strings.TrimSpace(fields["role_id"])
	entityIDs := parseIDList[string](fields["entity_ids"])
	userIDs := parseIDList[domain.UserID](fields["user_ids"])
	if roleID == "" || len(entityIDs) == 0 || len(userIDs) == 0 {
		writeError(w, "invalid_arg_name")
		return
	}
	change := h.Messages.AdminRemoveRoleAssignments
	if adding {
		change = h.Messages.AdminAddRoleAssignments
	}
	if err := change(r.Context(), principal.WorkspaceID, principal.UserID, roleID, entityIDs, userIDs); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// admin.roles.listAssignments reports role assignments scoped by any
// combination of role_ids and entity_ids, every assignment when it names
// neither. sort_dir orders them; the published clients name no sort key, so
// the order is member, entity, role (domain.RoleAssignmentPosition).
func (h Handler) adminRolesListAssignments(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminRolesRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	query := domain.RoleAssignmentQuery{RoleIDs: parseIDList[string](fields["role_ids"]), EntityIDs: parseIDList[string](fields["entity_ids"])}
	descending, ok := sortDirection(fields["sort_dir"])
	if !ok {
		writeError(w, "invalid_arg_name")
		return
	}
	limit, err := clampLimit(fields["limit"], 100, 200)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// The cursor names an assignment, not a list position, so it is checked
	// with its own decoder: the shared list-cursor check refused every cursor
	// this method minted, and page two was unreachable.
	cursor := domain.Cursor(strings.TrimSpace(fields["cursor"]))
	if _, _, err := domain.DecodeRoleAssignmentCursor(cursor); err != nil {
		writeError(w, "invalid_cursor")
		return
	}
	request := domain.PageRequest{Limit: limit, Cursor: cursor, Descending: descending}
	page, err := h.Messages.AdminListRoleAssignments(r.Context(), principal.WorkspaceID, principal.UserID, query, request)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	assignments := make([]map[string]any, 0, len(page.Assignments))
	for _, assignment := range page.Assignments {
		assignments = append(assignments, map[string]any{
			"role_id":     assignment.RoleID,
			"entity_id":   assignment.EntityID,
			"user_id":     string(assignment.UserID),
			"date_create": assignment.CreatedAt.UTC().Unix(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "role_assignments": assignments,
		"response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}})
}

// sortDirection reads a sort_dir: asc (the default) or desc.
func sortDirection(raw string) (descending, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "asc":
		return false, true
	case "desc":
		return true, true
	default:
		return false, false
	}
}

// admin.users.getExpiration reports when a guest account lapses. An account
// that does not lapse reports 0, which is what Slack reports for one.
func (h Handler) adminUsersGetExpiration(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teamID, targetID := strings.TrimSpace(fields["team_id"]), domain.UserID(strings.TrimSpace(fields["user_id"]))
	if teamID != "" && domain.WorkspaceID(teamID) != principal.WorkspaceID || targetID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	expiration, err := h.Messages.UserExpiration(r.Context(), principal.WorkspaceID, principal.UserID, targetID)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	timestamp := int64(0)
	if !expiration.IsZero() {
		timestamp = expiration.UTC().Unix()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "expiration_ts": timestamp})
}

// admin.users.session.list reports one member's live sessions. Each session is
// identified by the stored hash of its token and never by the token: an
// administrator reviewing who is signed in needs to tell sessions apart and end
// one, and neither needs the credential.
func (h Handler) adminUsersSessionList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teamID, targetID := strings.TrimSpace(fields["team_id"]), domain.UserID(strings.TrimSpace(fields["user_id"]))
	if teamID != "" && domain.WorkspaceID(teamID) != principal.WorkspaceID || targetID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	sessions, err := h.Messages.UserSessions(r.Context(), principal.WorkspaceID, principal.UserID, targetID)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	payload := make([]map[string]any, 0, len(sessions))
	for _, session := range sessions {
		row := map[string]any{
			"session_id": session.ID, "user_id": string(session.UserID),
			"team_id": string(principal.WorkspaceID), "expires_at": session.ExpiresAt.UTC().Unix(),
		}
		// A session whose start was never recorded says so by omitting the
		// field rather than by claiming it began at the epoch.
		if !session.CreatedAt.IsZero() {
			row["created"] = session.CreatedAt.UTC().Unix()
		}
		payload = append(payload, row)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "active_sessions": payload,
		"response_metadata": map[string]any{"next_cursor": ""},
	})
}

// sessionResetClients reads admin.users.session.reset's mobile_only and
// web_only. Each narrows the reset to one kind of session, so asking for both
// at once names no session at all and is refused rather than guessed at.
func sessionResetClients(fields map[string]string) (domain.SessionClients, bool) {
	flags, err := parseBoolFields(fields, "mobile_only", "web_only")
	if err != nil {
		return domain.SessionClientsAll, false
	}
	switch mobileOnly, webOnly := flags[0], flags[1]; {
	case mobileOnly && webOnly:
		return domain.SessionClientsAll, false
	case mobileOnly:
		return domain.SessionClientsMobile, true
	case webOnly:
		return domain.SessionClientsWeb, true
	default:
		return domain.SessionClientsAll, true
	}
}

// admin.users.session.resetBulk signs several members out at once. A member
// named in the request who is not a member of this workspace stops the whole
// thing before anything is revoked.
func (h Handler) adminUsersSessionResetBulk(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if teamID := strings.TrimSpace(fields["team_id"]); teamID != "" && domain.WorkspaceID(teamID) != principal.WorkspaceID {
		writeError(w, "invalid_arg_name")
		return
	}
	targets := parseIDList[domain.UserID](fields["user_ids"])
	clients, ok := sessionResetClients(fields)
	if len(targets) == 0 || !ok {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.ResetUserSessionsBulk(r.Context(), principal.WorkspaceID, principal.UserID, targets, clients); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminUsersSetAdmin(w http.ResponseWriter, r *http.Request) {
	h.adminUsersSetRole(w, r, domain.WorkspaceRoleAdmin)
}
func (h Handler) adminUsersSetOwner(w http.ResponseWriter, r *http.Request) {
	h.adminUsersSetRole(w, r, domain.WorkspaceRoleOwner)
}
func (h Handler) adminUsersSetRegular(w http.ResponseWriter, r *http.Request) {
	h.adminUsersSetRole(w, r, domain.WorkspaceRoleMember)
}

func (h Handler) adminUsersSetExpiration(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teamID, targetID, rawExpiration := strings.TrimSpace(fields["team_id"]), domain.UserID(strings.TrimSpace(fields["user_id"])), strings.TrimSpace(fields["expiration_ts"])
	// team_id selects a workspace within an organization and is optional for a
	// token that already names one. admin.users.getExpiration has always read
	// it that way; requiring it here made the same caller work on the read and
	// fail on the write.
	if (teamID != "" && domain.WorkspaceID(teamID) != principal.WorkspaceID) || targetID == "" || rawExpiration == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	seconds, err := strconv.ParseInt(rawExpiration, 10, 64)
	if err != nil || seconds < 0 {
		writeError(w, "invalid_arg_name")
		return
	}
	expiration := time.Time{}
	if seconds != 0 {
		expiration = time.Unix(seconds, 0).UTC()
	}
	if err := h.Messages.SetUserExpiration(r.Context(), principal.WorkspaceID, principal.UserID, targetID, expiration); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminUsersInvite(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teamID := strings.TrimSpace(fields["team_id"])
	if teamID == "" || domain.WorkspaceID(teamID) != principal.WorkspaceID || strings.TrimSpace(fields["email"]) == "" || strings.TrimSpace(fields["channel_ids"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	channels := parseIDList[domain.ConversationID](fields["channel_ids"])
	flags, err := parseBoolFields(fields, "resend", "is_restricted", "is_ultra_restricted")
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	var expiration time.Time
	if raw := strings.TrimSpace(fields["guest_expiration_ts"]); raw != "" {
		seconds, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || seconds <= 0 {
			writeError(w, "invalid_arg_name")
			return
		}
		expiration = time.Unix(seconds, 0).UTC()
	}
	err = h.Messages.AdminInviteUser(r.Context(), principal.WorkspaceID, principal.UserID, fields["email"], channels, fields["custom_message"], fields["real_name"], flags[0], flags[1], flags[2], expiration)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminUsersAssign(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	targetID := domain.UserID(strings.TrimSpace(fields["user_id"]))
	teamID := strings.TrimSpace(fields["team_id"])
	if teamID == "" || domain.WorkspaceID(teamID) != principal.WorkspaceID || targetID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	channels := []domain.ConversationID{}
	if strings.TrimSpace(fields["channel_ids"]) != "" {
		channels = parseIDList[domain.ConversationID](fields["channel_ids"])
	}
	tier, ok := assignGuestTier(fields)
	if !ok {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.AdminAssignUser(r.Context(), principal.WorkspaceID, principal.UserID, targetID, tier, channels); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// assignGuestTier reads admin.users.assign's is_restricted and
// is_ultra_restricted. A request that sends neither keeps the membership's
// tier, so reactivating a guest does not quietly promote them; one that sends
// either says what the member becomes, and both true names two tiers at once.
func assignGuestTier(fields map[string]string) (domain.GuestTier, bool) {
	_, restrictedSent := fields["is_restricted"]
	_, ultraSent := fields["is_ultra_restricted"]
	if !restrictedSent && !ultraSent {
		return domain.GuestTierUnchanged, true
	}
	flags, err := parseBoolFields(fields, "is_restricted", "is_ultra_restricted")
	if err != nil {
		return domain.GuestTierUnchanged, false
	}
	switch restricted, ultraRestricted := flags[0], flags[1]; {
	case restricted && ultraRestricted:
		return domain.GuestTierUnchanged, false
	case restricted:
		return domain.GuestTierMultiChannel, true
	case ultraRestricted:
		return domain.GuestTierSingleChannel, true
	default:
		return domain.GuestTierNone, true
	}
}

func (h Handler) adminInviteRequestApprove(w http.ResponseWriter, r *http.Request) {
	h.adminInviteRequestChange(w, r, true)
}

func (h Handler) adminInviteRequestDeny(w http.ResponseWriter, r *http.Request) {
	h.adminInviteRequestChange(w, r, false)
}

func (h Handler) adminInviteRequestChange(w http.ResponseWriter, r *http.Request, approve bool) {
	principal, err := h.authenticate(r, auth.ScopeAdminInvitesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teamID := strings.TrimSpace(fields["team_id"])
	id := domain.InviteRequestID(strings.TrimSpace(fields["invite_request_id"]))
	if teamID == "" || domain.WorkspaceID(teamID) != principal.WorkspaceID || id == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if approve {
		err = h.Messages.AdminApproveInviteRequest(r.Context(), principal.WorkspaceID, principal.UserID, id)
	} else {
		err = h.Messages.AdminDenyInviteRequest(r.Context(), principal.WorkspaceID, principal.UserID, id)
	}
	if err != nil {
		writeError(w, mapServiceError(err, "invite_request_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminInviteRequestsList(w http.ResponseWriter, r *http.Request) {
	h.adminInviteRequestsListStatus(w, r, domain.InviteRequestPending)
}

func (h Handler) adminInviteRequestsApprovedList(w http.ResponseWriter, r *http.Request) {
	h.adminInviteRequestsListStatus(w, r, domain.InviteRequestApproved)
}

func (h Handler) adminInviteRequestsDeniedList(w http.ResponseWriter, r *http.Request) {
	h.adminInviteRequestsListStatus(w, r, domain.InviteRequestDenied)
}

func (h Handler) adminInviteRequestsListStatus(w http.ResponseWriter, r *http.Request, status domain.InviteRequestStatus) {
	principal, err := h.authenticate(r, auth.ScopeAdminInvitesRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teamID := strings.TrimSpace(fields["team_id"])
	if teamID != "" && domain.WorkspaceID(teamID) != principal.WorkspaceID {
		writeError(w, "invalid_arg_name")
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	page, err := h.Messages.AdminListInviteRequests(r.Context(), principal.WorkspaceID, principal.UserID, status, request)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	requests := make([]map[string]any, 0, len(page.Requests))
	for _, value := range page.Requests {
		request := map[string]any{"id": value.ID, "team_id": value.WorkspaceID, "email": value.Email, "requested_by": value.RequestedBy, "status": value.Status, "date_created": value.CreatedAt.Unix()}
		if !value.ReviewedAt.IsZero() {
			request["date_reviewed"] = value.ReviewedAt.Unix()
		}
		requests = append(requests, request)
	}
	response := map[string]any{"ok": true, "response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}, "has_more": page.HasMore}
	switch status {
	case domain.InviteRequestPending:
		response["invite_requests"] = requests
	case domain.InviteRequestApproved:
		response["approved_requests"] = requests
	case domain.InviteRequestDenied:
		response["denied_requests"] = requests
	default:
		panic("unsupported invite request status")
	}
	writeJSON(w, http.StatusOK, response)
}

func (h Handler) adminAppApprove(w http.ResponseWriter, r *http.Request) {
	h.adminAppChange(w, r, true)
}

func (h Handler) adminAppRestrict(w http.ResponseWriter, r *http.Request) {
	h.adminAppChange(w, r, false)
}

func (h Handler) adminAppChange(w http.ResponseWriter, r *http.Request, approve bool) {
	principal, err := h.authenticate(r, auth.ScopeAdminAppsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teamID := strings.TrimSpace(fields["team_id"])
	appID := domain.AppID(strings.TrimSpace(fields["app_id"]))
	requestID := domain.AppRequestID(strings.TrimSpace(fields["request_id"]))
	if teamID != "" && domain.WorkspaceID(teamID) != principal.WorkspaceID || appID == "" && requestID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if approve {
		err = h.Messages.AdminApproveApp(r.Context(), principal.WorkspaceID, principal.UserID, appID, requestID)
	} else {
		err = h.Messages.AdminRestrictApp(r.Context(), principal.WorkspaceID, principal.UserID, appID, requestID)
	}
	if err != nil {
		writeError(w, mapServiceError(err, "app_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminAppsApprovedList(w http.ResponseWriter, r *http.Request) {
	h.adminAppsList(w, r, domain.AppApprovalApproved, "approved_apps")
}

func (h Handler) adminAppsRestrictedList(w http.ResponseWriter, r *http.Request) {
	h.adminAppsList(w, r, domain.AppApprovalRestricted, "restricted_apps")
}

func (h Handler) adminAppsRequestsList(w http.ResponseWriter, r *http.Request) {
	h.adminAppsList(w, r, domain.AppApprovalRequested, "app_requests")
}

func (h Handler) adminAppsList(w http.ResponseWriter, r *http.Request, status domain.AppApprovalStatus, key string) {
	principal, err := h.authenticate(r, auth.ScopeAdminAppsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teamID := strings.TrimSpace(fields["team_id"])
	if (teamID != "" && domain.WorkspaceID(teamID) != principal.WorkspaceID) || strings.TrimSpace(fields["enterprise_id"]) != "" {
		writeError(w, "invalid_arg_name")
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	page, err := h.Messages.AdminListApps(r.Context(), principal.WorkspaceID, principal.UserID, status, request)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	items := make([]map[string]any, 0, len(page.Apps))
	for _, value := range page.Apps {
		item := map[string]any{"app": map[string]any{"id": value.ID}, "date_updated": value.UpdatedAt.Unix()}
		if status == domain.AppApprovalRequested {
			item["id"] = value.RequestID
			item["date_created"] = value.CreatedAt.Unix()
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, key: items, "response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}, "has_more": page.HasMore})
}
func (h Handler) adminUsersSetRole(w http.ResponseWriter, r *http.Request, role domain.WorkspaceRole) {
	principal, err := h.authenticate(r, auth.ScopeAdminUsersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teamID, targetID := strings.TrimSpace(fields["team_id"]), domain.UserID(strings.TrimSpace(fields["user_id"]))
	if teamID == "" || domain.WorkspaceID(teamID) != principal.WorkspaceID || targetID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.SetUserRole(r.Context(), principal.WorkspaceID, principal.UserID, targetID, role); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminConversationRename(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel, name := domain.ConversationID(strings.TrimSpace(fields["channel_id"])), strings.TrimSpace(fields["name"])
	if channel == "" || name == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	conversation, err := h.Messages.AdminRenameConversation(r.Context(), principal.WorkspaceID, principal.UserID, channel, name)
	if err != nil {
		// /admin.conversations.rename declares name_taken for a collision.
		writeError(w, mapServiceErrorExists(err, "channel_not_found", "name_taken"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel_id": conversation.ID, "channel": conversationResponse(conversation)})
}

func (h Handler) adminConversationCreate(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["name"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	flags, err := parseBoolFields(fields, "is_private", "org_wide")
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	private, orgWide := flags[0], flags[1]
	// The pinned schema: team_id "is required unless you set org_wide=true",
	// and team_id_or_org_required is the code for neither. A team_id naming a
	// workspace this deployment does not hold is team_not_found.
	teamID := domain.WorkspaceID(strings.TrimSpace(fields["team_id"]))
	switch {
	case teamID == "" && !orgWide:
		writeError(w, "team_id_or_org_required")
		return
	case teamID != "" && teamID != principal.WorkspaceID:
		writeError(w, "team_not_found")
		return
	}
	conversation, err := h.Messages.CreateConversation(r.Context(), principal.WorkspaceID, principal.UserID, fields["name"], private, fields["description"])
	if err != nil {
		// The collision code belongs to the operation, not to the shared mapper:
		// a taken name reaches here as store.ErrAlreadyExists. A name the
		// channel cannot carry is invalid_name; the enum names no code for a
		// description that is too long, so that is the rejected argument.
		switch {
		case errors.Is(err, domain.ErrInvalidConversation):
			writeError(w, "invalid_name")
			return
		case errors.Is(err, domain.ErrConversationTextTooLong):
			writeError(w, "invalid_arg_name")
			return
		}
		writeError(w, mapServiceErrorExists(err, "name_taken", "name_taken"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel_id": conversation.ID, "channel": conversationResponse(conversation)})
}

func (h Handler) adminConversationArchive(w http.ResponseWriter, r *http.Request) {
	ok, conversation, err := h.changeAdminConversationArchived(w, r, true)
	if !ok {
		return
	}
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": conversationResponse(conversation)})
	case errors.Is(err, domain.ErrConversationAlreadyArchived):
		writeError(w, "already_archived")
	case errors.Is(err, domain.ErrCannotArchiveDefault):
		writeError(w, "cant_archive_general")
	case errors.Is(err, domain.ErrInvalidConversation):
		writeError(w, "channel_type_not_supported")
	default:
		writeError(w, mapServiceError(err, "channel_not_found"))
	}
}

func (h Handler) adminConversationUnarchive(w http.ResponseWriter, r *http.Request) {
	ok, conversation, err := h.changeAdminConversationArchived(w, r, false)
	if !ok {
		return
	}
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": conversationResponse(conversation)})
	case errors.Is(err, domain.ErrConversationNotArchived):
		writeError(w, "channel_not_archived")
	case errors.Is(err, domain.ErrInvalidConversation):
		writeError(w, "channel_type_not_supported")
	default:
		writeError(w, mapServiceError(err, "channel_not_found"))
	}
}

func (h Handler) adminConversationDelete(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	if channel == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.AdminDeleteConversation(r.Context(), principal.WorkspaceID, principal.UserID, channel); err != nil {
		writeError(w, mapAdminError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminConversationAccessGroupAdd(w http.ResponseWriter, r *http.Request) {
	h.adminConversationAccessGroupChange(w, r, true)
}

func (h Handler) adminConversationAccessGroupRemove(w http.ResponseWriter, r *http.Request) {
	h.adminConversationAccessGroupChange(w, r, false)
}

func (h Handler) adminConversationAccessGroupChange(w http.ResponseWriter, r *http.Request, add bool) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	conversationID := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	groupID := domain.UserGroupID(strings.TrimSpace(fields["group_id"]))
	if conversationID == "" || groupID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if add {
		err = h.Messages.AdminAddConversationAccessGroup(r.Context(), principal.WorkspaceID, principal.UserID, conversationID, groupID)
	} else {
		err = h.Messages.AdminRemoveConversationAccessGroup(r.Context(), principal.WorkspaceID, principal.UserID, conversationID, groupID)
	}
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminConversationAccessGroupsList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	conversationID := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	if conversationID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	groups, err := h.Messages.AdminListConversationAccessGroups(r.Context(), principal.WorkspaceID, principal.UserID, conversationID)
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	values := make([]string, 0, len(groups))
	for _, groupID := range groups {
		values = append(values, string(groupID))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group_ids": values})
}

func (h Handler) changeAdminConversationArchived(w http.ResponseWriter, r *http.Request, archived bool) (bool, domain.Conversation, error) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return false, domain.Conversation{}, nil
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return false, domain.Conversation{}, nil
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	if channel == "" {
		writeError(w, "invalid_arg_name")
		return false, domain.Conversation{}, nil
	}
	conversation, err := h.Messages.AdminSetConversationArchived(r.Context(), principal.WorkspaceID, principal.UserID, channel, archived)
	return true, conversation, err
}

func (h Handler) adminConversationInvite(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	usersField := strings.TrimSpace(fields["users"])
	if usersField == "" {
		usersField = strings.TrimSpace(fields["user_ids"])
	}
	if channel == "" || usersField == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	users := parseIDList[domain.UserID](usersField)
	conversation, err := h.Messages.AdminInviteConversationMembers(r.Context(), principal.WorkspaceID, principal.UserID, channel, users)
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": conversationResponse(conversation)})
}

// admin.conversations.bulkArchive and .bulkDelete act on several channels. The
// service checks every channel before it changes one.
func (h Handler) adminConversationBulkArchive(w http.ResponseWriter, r *http.Request) {
	h.adminConversationBulk(w, r, true)
}

func (h Handler) adminConversationBulkDelete(w http.ResponseWriter, r *http.Request) {
	h.adminConversationBulk(w, r, false)
}

func (h Handler) adminConversationBulk(w http.ResponseWriter, r *http.Request, archive bool) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	ids := parseIDList[domain.ConversationID](fields["channel_ids"])
	if len(ids) == 0 {
		writeError(w, "invalid_arg_name")
		return
	}
	act := h.Messages.AdminBulkDeleteConversations
	if archive {
		act = h.Messages.AdminBulkArchiveConversations
	}
	if err := act(r.Context(), principal.WorkspaceID, principal.UserID, ids); err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// admin.conversations.convertToPublic is the reverse of convertToPrivate, and
// is stricter: it shows what was said to people who never could read it, which
// nothing in the product can take back.
func (h Handler) adminConversationConvertToPublic(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	if channel == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	conversation, err := h.Messages.AdminConvertConversationToPublic(r.Context(), principal.WorkspaceID, principal.UserID, channel)
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": conversationResponse(conversation)})
}

func (h Handler) adminConversationConvertToPrivate(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	if channel == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	conversation, err := h.Messages.AdminConvertConversationToPrivate(r.Context(), principal.WorkspaceID, principal.UserID, channel)
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": conversationResponse(conversation)})
}

// admin.conversations.search finds channels. query is optional (every
// channel when it is absent); search_channel_types, sort and sort_dir narrow
// and order the result with the codes the pinned enum declares for each.
// limit is "between 1 - 20 both inclusive. Default is 10."
func (h Handler) adminConversationSearch(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if !namesOnlyThisWorkspace(parseIDList[domain.WorkspaceID](fields["team_ids"]), principal.WorkspaceID) {
		writeError(w, "team_not_found")
		return
	}
	search := domain.ConversationSearch{Query: fields["query"], Sort: domain.ConversationSortMemberCount}
	if raw := strings.TrimSpace(fields["sort"]); raw != "" {
		search.Sort = domain.ConversationSearchSort(raw)
	}
	if !search.Sort.Valid() {
		writeError(w, "invalid_sort")
		return
	}
	descending, ok := sortDirection(fields["sort_dir"])
	if !ok {
		writeError(w, "invalid_sort_dir")
		return
	}
	if !search.ApplyChannelTypes(parseIDList[string](fields["search_channel_types"])) {
		writeError(w, "invalid_search_channel_type")
		return
	}
	limit, err := clampLimit(fields["limit"], 10, 20)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	cursor := domain.Cursor(strings.TrimSpace(fields["cursor"]))
	if _, _, err := domain.DecodeConversationSearchCursor(cursor, search.Sort); err != nil {
		writeError(w, "invalid_cursor")
		return
	}
	request := domain.PageRequest{Limit: limit, Cursor: cursor, Descending: descending}
	page, err := h.Messages.AdminSearchConversations(r.Context(), principal.WorkspaceID, principal.UserID, search, request)
	if err != nil {
		writeError(w, mapAdminError(err, "fatal_error"))
		return
	}
	conversations := make([]map[string]any, 0, len(page.Conversations))
	for _, conversation := range page.Conversations {
		conversations = append(conversations, map[string]any{
			"id": conversation.ID, "name": conversation.Name, "purpose": conversation.Purpose,
			"is_archived": conversation.Archived, "is_private": conversation.PrivateFlag(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "conversations": conversations, "response_metadata": map[string]any{"next_cursor": page.NextCursor}, "has_more": page.HasMore, "total_count": len(conversations)})
}

func (h Handler) adminConversationGetTeams(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["channel_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_cursor")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	teams, hasMore, nextCursor, err := h.Messages.AdminConversationTeams(r.Context(), principal.WorkspaceID, principal.UserID, domain.ConversationID(strings.TrimSpace(fields["channel_id"])), request)
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "team_ids": teams, "response_metadata": map[string]any{"next_cursor": nextCursor}, "has_more": hasMore})
}

func (h Handler) adminConversationSetTeams(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["channel_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	orgChannel, err := parseBoolField(fields["org_channel"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	rawTeams := fields["target_team_ids"]
	if strings.TrimSpace(rawTeams) == "" {
		rawTeams = fields["team_id"]
	}
	teams := make([]domain.WorkspaceID, 0)
	for _, raw := range strings.Split(rawTeams, ",") {
		if strings.TrimSpace(raw) != "" {
			teams = append(teams, domain.WorkspaceID(strings.TrimSpace(raw)))
		}
	}
	// The pinned parameter description for target_team_ids requires that every
	// workspace belong to the organization the token was issued for. Every other
	// admin.* handler compares the supplied team against the principal's; this one
	// forwarded the list verbatim, so a workspace-A token could attach A's channel
	// to workspace B. The service-layer check only asserts that the workspace
	// exists (internal/service/messages.go AdminSetConversationTeams).
	if _, ok := foreignWorkspace(teams, principal.WorkspaceID); ok {
		writeError(w, "invalid_team")
		return
	}
	if err := h.Messages.AdminSetConversationTeams(r.Context(), principal.WorkspaceID, principal.UserID, domain.ConversationID(strings.TrimSpace(fields["channel_id"])), teams, orgChannel); err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminConversationDisconnectShared(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["channel_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	teams := make([]domain.WorkspaceID, 0)
	for _, raw := range strings.Split(fields["leaving_team_ids"], ",") {
		if value := strings.TrimSpace(raw); value != "" {
			teams = append(teams, domain.WorkspaceID(value))
		}
	}
	if err := h.Messages.AdminDisconnectSharedConversation(r.Context(), principal.WorkspaceID, principal.UserID, domain.ConversationID(strings.TrimSpace(fields["channel_id"])), teams); err != nil {
		writeError(w, mapAdminError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminConnectedChannelInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channels := make([]domain.ConversationID, 0)
	for _, raw := range strings.Split(fields["channel_ids"], ",") {
		if value := strings.TrimSpace(raw); value != "" {
			channels = append(channels, domain.ConversationID(value))
		}
	}
	teams := make([]domain.WorkspaceID, 0)
	for _, raw := range strings.Split(fields["team_ids"], ",") {
		if value := strings.TrimSpace(raw); value != "" {
			teams = append(teams, domain.WorkspaceID(value))
		}
	}
	values, more, next, err := h.Messages.AdminConnectedChannelInfo(r.Context(), principal.WorkspaceID, principal.UserID, channels, teams, request)
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_arguments"))
		return
	}
	channelsResponse := make([]map[string]any, 0, len(values))
	for _, value := range values {
		channelsResponse = append(channelsResponse, map[string]any{"id": value.ChannelID, "internal_team_ids": value.InternalTeamIDs, "original_connected_channel_id": value.OriginalConnectedChannelID, "original_connected_host_id": value.OriginalConnectedHostID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channels": channelsResponse, "response_metadata": map[string]any{"next_cursor": next}, "has_more": more})
}

type conversationPreferencePayload struct {
	Types []string `json:"type"`
	Users []string `json:"user"`
}

type conversationPrefsPayload struct {
	CanThread  conversationPreferencePayload `json:"can_thread"`
	WhoCanPost conversationPreferencePayload `json:"who_can_post"`
}

func (h Handler) adminConversationGetPrefs(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	if channel == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	prefs, err := h.Messages.AdminGetConversationPrefs(r.Context(), principal.WorkspaceID, principal.UserID, channel)
	if err != nil {
		writeError(w, mapAdminError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "prefs": conversationPrefsResponse(prefs)})
}

func (h Handler) adminConversationSetPrefs(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminConversationsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	if channel == "" || strings.TrimSpace(fields["prefs"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	var payload conversationPrefsPayload
	if err := json.Unmarshal([]byte(fields["prefs"]), &payload); err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	prefs := conversationPrefsFromPayload(channel, payload)
	if _, err := h.Messages.AdminSetConversationPrefs(r.Context(), principal.WorkspaceID, principal.UserID, channel, prefs); err != nil {
		writeError(w, mapAdminError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func conversationPrefsFromPayload(channel domain.ConversationID, payload conversationPrefsPayload) domain.ConversationPrefs {
	canThread := domain.ConversationPreferenceList{Types: make([]domain.ConversationPreferenceType, 0, len(payload.CanThread.Types)), Users: make([]domain.UserID, 0, len(payload.CanThread.Users))}
	for _, value := range payload.CanThread.Types {
		canThread.Types = append(canThread.Types, domain.ConversationPreferenceType(value))
	}
	for _, value := range payload.CanThread.Users {
		canThread.Users = append(canThread.Users, domain.UserID(value))
	}
	whoCanPost := domain.ConversationPreferenceList{Types: make([]domain.ConversationPreferenceType, 0, len(payload.WhoCanPost.Types)), Users: make([]domain.UserID, 0, len(payload.WhoCanPost.Users))}
	for _, value := range payload.WhoCanPost.Types {
		whoCanPost.Types = append(whoCanPost.Types, domain.ConversationPreferenceType(value))
	}
	for _, value := range payload.WhoCanPost.Users {
		whoCanPost.Users = append(whoCanPost.Users, domain.UserID(value))
	}
	return domain.ConversationPrefs{ConversationID: channel, CanThread: canThread, WhoCanPost: whoCanPost}
}

func conversationPrefsResponse(value domain.ConversationPrefs) map[string]any {
	return map[string]any{"can_thread": map[string]any{"type": value.CanThread.Types, "user": value.CanThread.Users}, "who_can_post": map[string]any{"type": value.WhoCanPost.Types, "user": value.WhoCanPost.Users}}
}

// emojiList is emoji.list. Its cache_ts is the instant the workspace's custom
// emoji set last changed, in Slack's "seconds.micros" form, so a client that
// caches the list by cache_ts refetches after an add, alias, rename or removal.
// It used to be the built-in catalog's revision hash, which neither had Slack's
// shape nor moved when the custom set did.
func (h Handler) emojiList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeEmojiRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	includeCategories, err := parseBoolField(fields["include_categories"])
	if err != nil {
		writeError(w, "invalid_arguments")
		return
	}
	values, err := h.Messages.Emojis(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	revision, err := h.Messages.EmojiRevision(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	response := map[string]any{
		"ok":       true,
		"emoji":    emojiResponse(h.origin(r), values),
		"cache_ts": emojiCacheTimestamp(revision),
	}
	if includeCategories {
		response["categories_version"] = slackemoji.CategoriesVersion
		response["categories"] = slackemoji.Categories()
	}
	writeJSON(w, http.StatusOK, response)
}

func emojiCacheTimestamp(revision time.Time) string {
	if revision.IsZero() {
		return "0.000000"
	}
	return slackTimestamp(revision)
}

// emojiResponse is emoji.list's name-to-URL map. An uploaded emoji's image URL
// is stored origin-relative and is answered absolute, as Slack's are.
func emojiResponse(origin string, values []domain.CustomEmoji) map[string]string {
	result := make(map[string]string, len(values))
	for _, value := range values {
		if value.AliasFor != "" {
			result[value.Name] = "alias:" + value.AliasFor
		} else {
			result[value.Name] = slackobject.Absolute(origin, value.URL)
		}
	}
	return result
}

// adminEmojiList is admin.emoji.list. It requires `admin.teams:read` rather
// than `emoji:read`, and unlike emoji.list it is cursor-paginated and answers
// each emoji as an object — {"url", "date_created", "uploaded_by"} — which is
// what the official SDKs model (the Java client's admin Emoji type); the
// emoji.list string map made strict clients fail to decode the response.
func (h Handler) adminEmojiList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminTeamsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// The pinned parameter documents 1–1000 inclusive.
	limit, err := clampLimit(fields["limit"], 100, 1000)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	cursor, err := decodeCursor(fields["cursor"], "invalid_cursor")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	after, _ := domain.DecodeListCursor(cursor)
	values, err := h.Messages.Emojis(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	// The service lists by name, so the name is the keyset position.
	start := sort.Search(len(values), func(index int) bool { return values[index].Name > after })
	page := values[start:]
	nextCursor := ""
	if len(page) > limit {
		page = page[:limit]
		next, err := domain.NewListCursor(page[len(page)-1].Name)
		if err != nil {
			writeError(w, mapServiceError(err, "fatal_error"))
			return
		}
		nextCursor = string(next)
	}
	emoji := make(map[string]any, len(page))
	for _, value := range page {
		imageURL := slackobject.Absolute(h.origin(r), value.URL)
		if value.AliasFor != "" {
			imageURL = "alias:" + value.AliasFor
		}
		var created int64
		if !value.CreatedAt.IsZero() {
			created = value.CreatedAt.Unix()
		}
		emoji[value.Name] = map[string]any{"url": imageURL, "date_created": created, "uploaded_by": string(value.CreatedBy)}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"emoji":             emoji,
		"response_metadata": map[string]any{"next_cursor": nextCursor},
	})
}

func (h Handler) adminEmojiAdd(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.adminEmojiFields(w, r)
	if !ok {
		return
	}
	if err := h.Messages.AdminAddEmoji(r.Context(), principal.WorkspaceID, principal.UserID, fields["name"], fields["url"]); err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
func (h Handler) adminEmojiAddAlias(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.adminEmojiFields(w, r)
	if !ok {
		return
	}
	// The second argument is the reason a NOT-FOUND is reported with, and this
	// route named fatal_error. Aliasing an emoji that does not exist is an
	// ordinary mistake with an ordinary answer, and telling a client that
	// something broke unexpectedly is both wrong and unactionable — it cannot
	// be told apart from a genuine fault. Its two neighbours, remove and rename,
	// already answer emoji_not_found for the very same condition.
	if err := h.Messages.AdminAddEmojiAlias(r.Context(), principal.WorkspaceID, principal.UserID, fields["name"], fields["alias_for"]); err != nil {
		writeError(w, mapServiceError(err, "emoji_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
func (h Handler) adminEmojiRemove(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.adminEmojiFields(w, r)
	if !ok {
		return
	}
	if err := h.Messages.AdminRemoveEmoji(r.Context(), principal.WorkspaceID, principal.UserID, fields["name"]); err != nil {
		writeError(w, mapServiceError(err, "emoji_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
func (h Handler) adminEmojiRename(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.adminEmojiFields(w, r)
	if !ok {
		return
	}
	if err := h.Messages.AdminRenameEmoji(r.Context(), principal.WorkspaceID, principal.UserID, fields["name"], fields["new_name"]); err != nil {
		writeError(w, mapServiceError(err, "emoji_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
func (h Handler) adminEmojiFields(w http.ResponseWriter, r *http.Request) (auth.Principal, map[string]string, bool) {
	// Pinned admin.emoji.add/addAlias/remove/rename all require
	// `admin.teams:write`; `admin.emoji:write` is not a Slack scope.
	principal, err := h.authenticate(r, auth.ScopeAdminTeamsWrite)
	if err != nil {
		writeAuthError(w, err)
		return auth.Principal{}, nil, false
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return auth.Principal{}, nil, false
	}
	if strings.TrimSpace(fields["name"]) == "" {
		writeError(w, "invalid_arg_name")
		return auth.Principal{}, nil, false
	}
	return principal, fields, true
}

func (h Handler) conversationInfo(w http.ResponseWriter, r *http.Request) {
	// Pinned /conversations.info: channels:read, groups:read, im:read or
	// mpim:read by the conversation's type. Enforcing no scope let a
	// chat:write-only token read every channel's topic, purpose and privacy.
	principal, err := h.authenticateConversation(r, conversationReadGrant)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	conversationID := strings.TrimSpace(fields["channel"])
	if conversationID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	options, err := parseBoolFields(fields, "include_num_members", "include_locale")
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	conversation, ok := h.authorizedConversation(w, r, principal, conversationReadGrant, domain.ConversationID(conversationID), "channel_not_found")
	if !ok {
		return
	}
	response := conversationResponse(conversation)
	if options[0] && conversation.Kind != domain.ConversationTypeIM {
		response["num_members"] = conversation.NumMembers
	}
	if options[1] {
		response["locale"] = workspaceLocale
	}
	canvas, canvasErr := h.Messages.ConversationCanvas(r.Context(), principal.WorkspaceID, principal.UserID, conversation.ID)
	if canvasErr == nil {
		var document struct {
			Sections []json.RawMessage `json:"sections"`
		}
		_ = json.Unmarshal([]byte(canvas.DocumentContent), &document)
		response["properties"] = map[string]any{"canvas": map[string]any{"file_id": canvas.ID, "is_empty": len(document.Sections) == 0}}
	} else if !errors.Is(canvasErr, store.ErrNotFound) {
		writeError(w, mapServiceError(canvasErr, "channel_not_found"))
		return
	}
	if err := h.describeCodeChannel(r, principal, conversation.ID, response); err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": response})
}

func (h Handler) userInfo(w http.ResponseWriter, r *http.Request) {
	// Pinned /users.info token parameter: "Requires scope: `users:read`".
	// Email is independently omitted below unless users:read.email is present.
	principal, err := h.authenticate(r, auth.ScopeUsersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// `user` is required. Slack answers its absence user_not_found; reading
	// it as the caller answered a question nobody asked.
	requested := domain.UserID(strings.TrimSpace(fields["user"]))
	if requested == "" {
		writeError(w, "user_not_found")
		return
	}
	includeLocale, err := parseBoolField(fields["include_locale"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	user, err := h.Messages.UserInfo(r.Context(), principal.WorkspaceID, principal.UserID, requested)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	member := slackobject.User(h.origin(r), user, principal.HasScope(auth.ScopeUsersReadEmail))
	if includeLocale {
		member["locale"] = memberLocale(user)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": member})
}

func (h Handler) usersIdentity(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeIdentityBasic)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if refuseBotToken(w, principal) {
		return
	}
	user, err := h.Messages.UserInfo(r.Context(), principal.WorkspaceID, principal.UserID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_auth"))
		return
	}
	team, err := h.Messages.WorkspaceInfo(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_auth"))
		return
	}
	// Sign in with Slack widens the identity with each scope granted:
	// identity.email adds the address, identity.avatar the photo sizes, and
	// identity.team the workspace's name and domain. Only the id and name were
	// ever returned, whatever the grant.
	identityUser := map[string]any{"id": user.ID, "name": user.Name}
	if principal.HasScope(auth.ScopeIdentityEmail) {
		identityUser["email"] = user.Email
	}
	if principal.HasScope(auth.ScopeIdentityAvatar) {
		for size, image := range map[string]string{
			"image_24": user.Profile.Image24, "image_32": user.Profile.Image32, "image_48": user.Profile.Image48,
			"image_72": user.Profile.Image72, "image_192": user.Profile.Image192, "image_512": user.Profile.Image512,
			"image_1024": user.Profile.Image1024,
		} {
			identityUser[size] = image
		}
	}
	identityTeam := map[string]any{"id": team.ID}
	if principal.HasScope(auth.ScopeIdentityTeam) {
		identityTeam["name"] = team.Name
		identityTeam["domain"] = team.Domain
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": identityUser, "team": identityTeam})
}

func (h Handler) lookupUserByEmail(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeUsersReadEmail)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["email"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	user, err := h.Messages.UserByEmail(r.Context(), principal.WorkspaceID, principal.UserID, fields["email"])
	if err != nil {
		writeError(w, mapServiceError(err, "users_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": slackobject.User(h.origin(r), user, true)})
}

func (h Handler) usersList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeUsersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if namesForeignTeam(fields, principal) {
		writeError(w, "invalid_arg_name")
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_cursor")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	includeLocale, err := parseBoolField(fields["include_locale"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	page, err := h.Messages.Users(r.Context(), principal.WorkspaceID, principal.UserID, request)
	if err != nil {
		// /users.list enumerates invalid_auth and org_login_required, not
		// team_not_found.
		writeError(w, mapServiceError(err, "invalid_auth"))
		return
	}
	members := make([]map[string]any, 0, len(page.Users))
	for _, user := range page.Users {
		member := slackobject.User(h.origin(r), user, principal.HasScope(auth.ScopeUsersReadEmail))
		if includeLocale {
			member["locale"] = memberLocale(user)
		}
		members = append(members, member)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "members": members, "cache_ts": time.Now().Unix(), "response_metadata": map[string]any{"next_cursor": page.NextCursor}, "has_more": page.HasMore})
}

func decodeConversationListFields(fields map[string]string) (domain.ConversationListRequest, error) {
	limit, err := clampLimit(fields["limit"], 100, 1000)
	if err != nil {
		return domain.ConversationListRequest{}, err
	}
	// /conversations.list declares invalid_arg_name and not invalid_cursor;
	// /users.conversations declares both, so the narrower shared code is the one
	// both operations accept.
	cursor, err := decodeCursor(fields["cursor"], "invalid_arg_name")
	if err != nil {
		return domain.ConversationListRequest{}, err
	}
	excludeArchived, err := parseBoolField(fields["exclude_archived"])
	if err != nil {
		return domain.ConversationListRequest{}, err
	}
	types := []string{}
	if raw := strings.TrimSpace(fields["types"]); raw != "" {
		types = strings.Split(raw, ",")
	}
	conversationTypes, err := domain.NormalizeConversationTypes(types)
	if err != nil {
		return domain.ConversationListRequest{}, err
	}
	return domain.ConversationListRequest{Limit: limit, Cursor: cursor, ExcludeArchived: excludeArchived, Types: conversationTypes}, nil
}

func (h Handler) getUserProfile(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeUsersProfileRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	requested := domain.UserID(strings.TrimSpace(fields["user"]))
	if requested == "" {
		requested = principal.UserID
	}
	user, err := h.Messages.UserInfo(r.Context(), principal.WorkspaceID, principal.UserID, requested)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	includeLabels, err := parseBoolField(fields["include_labels"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	profile := slackobject.Profile(h.origin(r), user)
	if !principal.HasScope(auth.ScopeUsersReadEmail) {
		delete(profile, "email")
	}
	customFields, err := h.profileFieldValues(r.Context(), principal.WorkspaceID, principal.UserID, requested, includeLabels)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	profile["fields"] = customFields
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": profile})
}

// profileFieldValues reads a member's custom profile field values for a Slack
// profile response, keyed by field id the way users.profile.get reports them. A
// member with none set is reported as null, which is what Slack returns rather
// than an empty object, and hidden fields the reader may not see are already
// filtered by the service. withLabels adds each field's label beside its
// value, as users.profile.get's include_labels asks.
func (h Handler) profileFieldValues(ctx context.Context, workspaceID domain.WorkspaceID, actorID, targetID domain.UserID, withLabels bool) (any, error) {
	values, err := h.Messages.UserProfileFields(ctx, workspaceID, actorID, targetID)
	if err != nil {
		return nil, err
	}
	if len(values) == 0 {
		return nil, nil
	}
	var labels map[domain.ProfileFieldID]string
	if withLabels {
		definitions, err := h.Messages.WorkspaceProfileFields(ctx, workspaceID, actorID)
		if err != nil {
			return nil, err
		}
		labels = make(map[domain.ProfileFieldID]string, len(definitions))
		for _, definition := range definitions {
			labels[definition.ID] = definition.Label
		}
	}
	fields := make(map[string]any, len(values))
	for _, value := range values {
		entry := map[string]any{"value": value.Value, "alt": value.Alt}
		if withLabels {
			entry["label"] = labels[value.FieldID]
		}
		fields[string(value.FieldID)] = entry
	}
	return fields, nil
}

func (h Handler) getPresence(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeUsersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	requested := domain.UserID(strings.TrimSpace(fields["user"]))
	if requested == "" {
		requested = principal.UserID
	}
	user, err := h.Messages.UserInfo(r.Context(), principal.WorkspaceID, principal.UserID, requested)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	now := time.Now().UTC()
	presence := user.PresenceAt(now)
	response := map[string]any{"ok": true, "presence": presence}
	// Slack reports the detail only for the caller's own presence: how many
	// of their clients are connected, why they are away, and when they were
	// last active. Auto-away is the automatic kind: connected, not away by
	// choice, and idle.
	if user.ID == principal.UserID {
		connections, err := h.Messages.ClientConnectionCount(r.Context(), principal.WorkspaceID, principal.UserID)
		if err != nil {
			writeError(w, mapServiceError(err, "user_not_found"))
			return
		}
		online := connections > 0
		response["online"] = online
		response["manual_away"] = user.Presence == domain.PresenceAway
		response["auto_away"] = user.Presence != domain.PresenceAway && online && presence == "away"
		response["connection_count"] = connections
		response["last_activity"] = unixSeconds(user.LastActiveAt)
	}
	writeJSON(w, http.StatusOK, response)
}

func (h Handler) setPresence(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeUsersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	presence := domain.Presence(strings.TrimSpace(fields["presence"]))
	if presence != domain.PresenceAuto && presence != domain.PresenceAway {
		writeError(w, "invalid_presence")
		return
	}
	if _, err := h.Messages.SetUserPresence(r.Context(), principal.WorkspaceID, principal.UserID, presence); err != nil {
		// /users.setPresence acts on the caller's own record and declares no
		// missing-user code; it does declare fatal_error.
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// dndResponse renders a member's Do Not Disturb state. The snooze fields are
// the caller's own: Slack reports another member's schedule but not whether,
// or until when, they have snoozed notifications.
func dndResponse(value domain.DoNotDisturb, now time.Time, includeSnooze bool) map[string]any {
	response := map[string]any{
		"ok": true, "dnd_enabled": value.Enabled, "next_dnd_start_ts": unixSeconds(value.NextStartAt), "next_dnd_end_ts": unixSeconds(value.NextEndAt),
	}
	if includeSnooze {
		response["snooze_enabled"] = value.SnoozeEnabled(now)
		response["snooze_endtime"] = unixSeconds(value.SnoozeUntil)
		response["snooze_remaining"] = value.SnoozeRemaining(now)
	}
	return response
}

func unixSeconds(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.Unix()
}

func (h Handler) dndInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeDNDRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	requested := domain.UserID(strings.TrimSpace(fields["user"]))
	value, err := h.Messages.DoNotDisturbInfo(r.Context(), principal.WorkspaceID, principal.UserID, requested)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, dndResponse(value, time.Now().UTC(), requested == "" || requested == principal.UserID))
}

func (h Handler) dndEnd(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeDNDWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if refuseBotToken(w, principal) {
		return
	}
	// /dnd.endDnd declares `unknown_error`; `dnd_not_active` is in no pinned enum.
	if err := h.Messages.EndDND(r.Context(), principal.WorkspaceID, principal.UserID); err != nil {
		writeError(w, mapServiceError(err, "unknown_error"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) dndEndSnooze(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeDNDWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if refuseBotToken(w, principal) {
		return
	}
	// /dnd.endSnooze declares `snooze_not_active`, which was never emitted.
	value, err := h.Messages.EndSnooze(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "snooze_not_active"))
		return
	}
	writeJSON(w, http.StatusOK, dndResponse(value, time.Now().UTC(), true))
}

func (h Handler) dndSetSnooze(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeDNDWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if refuseBotToken(w, principal) {
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// /dnd.setSnooze declares missing_duration for an absent num_minutes and
	// snooze_failed for a duration it will not apply; it declares no
	// invalid_arguments.
	if strings.TrimSpace(fields["num_minutes"]) == "" {
		writeError(w, "missing_duration")
		return
	}
	minutes, err := strconv.ParseInt(strings.TrimSpace(fields["num_minutes"]), 10, 64)
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.SetSnooze(r.Context(), principal.WorkspaceID, principal.UserID, minutes)
	if err != nil {
		writeError(w, mapServiceError(err, "snooze_failed"))
		return
	}
	response := dndResponse(value, time.Now().UTC(), true)
	writeJSON(w, http.StatusOK, response)
}

// dndTeamInfoPage and dndTeamInfoLimit bound the membership read behind an
// unfiltered dnd.teamInfo, which has to name every member. Reaching the bound is
// reported as request_timeout, never as a shorter member list.
const (
	dndTeamInfoPage  = 200
	dndTeamInfoLimit = 20000
)

func (h Handler) dndTeamInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeDNDRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	requested := make([]domain.UserID, 0)
	seen := make(map[domain.UserID]struct{})
	if raw := strings.TrimSpace(fields["users"]); raw != "" {
		for _, item := range strings.Split(raw, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				writeError(w, "invalid_arg_name")
				return
			}
			userID := domain.UserID(item)
			if _, exists := seen[userID]; !exists {
				seen[userID] = struct{}{}
				requested = append(requested, userID)
			}
		}
	} else {
		// With no `users` argument the answer is the whole workspace. This read one
		// page of a thousand, discarded page.NextCursor and answered ok:true, so a
		// larger workspace was told an arbitrary subset was its full membership —
		// the same silent truncation files.list used to commit.
		request := domain.PageRequest{Limit: dndTeamInfoPage}
		for read := 0; ; read += dndTeamInfoPage {
			if read >= dndTeamInfoLimit {
				// The bound was reached with the membership unread; a short list
				// here is indistinguishable from a complete one.
				writeError(w, "request_timeout")
				return
			}
			page, listErr := h.Messages.Users(r.Context(), principal.WorkspaceID, principal.UserID, request)
			if listErr != nil {
				writeError(w, mapServiceError(listErr, "invalid_auth"))
				return
			}
			for _, user := range page.Users {
				if _, exists := seen[user.ID]; !exists {
					seen[user.ID] = struct{}{}
					requested = append(requested, user.ID)
				}
			}
			if !page.HasMore {
				break
			}
			request.Cursor = page.NextCursor
		}
	}
	sort.Slice(requested, func(left, right int) bool { return requested[left] < requested[right] })
	users := make(map[string]any, len(requested))
	now := time.Now().UTC()
	for _, requestedID := range requested {
		value, infoErr := h.Messages.DoNotDisturbInfo(r.Context(), principal.WorkspaceID, principal.UserID, requestedID)
		if infoErr != nil {
			writeError(w, mapServiceError(infoErr, "user_not_found"))
			return
		}
		response := dndResponse(value, now, requestedID == principal.UserID)
		delete(response, "ok")
		users[string(requestedID)] = response
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "users": users})
}

func (h Handler) setUserProfile(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeUsersProfileWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// users.profile.set takes either a whole profile object or the single-field
	// name/value form Slack documents as its alternative. The name/value form maps
	// a standard field the same way the object does, and treats any other name as
	// a custom profile field id — the field the workspace defined — so setting one
	// custom value needs no JSON.
	var profileFields decodedProfile
	if raw := strings.TrimSpace(fields["profile"]); raw != "" {
		profileFields, err = decodeProfileJSON(raw)
	} else if name := strings.TrimSpace(fields["name"]); name != "" {
		profileFields, err = singleFieldProfile(name, fields["value"])
	} else {
		writeError(w, "invalid_arg_name")
		return
	}
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	// user names whose profile changes: "This argument may only be specified by
	// team admins" (pinned schema). It used to be ignored, so an administrator
	// editing a member changed their own profile and was told it worked.
	targetID := principal.UserID
	if named := domain.UserID(strings.TrimSpace(fields["user"])); named != "" {
		targetID = named
	}
	current, err := h.Messages.UserInfo(r.Context(), principal.WorkspaceID, principal.UserID, targetID)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	profile := current.Profile
	profile.FirstName, profile.LastName = current.NameParts()
	// real_name is the two parts joined, so setting it sets both, split at
	// its first space; a first_name or last_name given beside it wins for its
	// part.
	if realName, ok := profileFields.Strings["real_name"]; ok {
		first, last, _ := strings.Cut(strings.TrimSpace(realName), " ")
		profile.FirstName, profile.LastName = first, strings.TrimSpace(last)
	}
	for name, value := range profileFields.Strings {
		switch name {
		case "first_name":
			profile.FirstName = value
		case "last_name":
			profile.LastName = value
		case "phone":
			profile.Phone = value
		case "display_name":
			profile.DisplayName = value
		case "title":
			profile.Title = value
		case "pronouns":
			profile.Pronouns = value
		case "status_text":
			profile.StatusText = value
		case "status_emoji":
			profile.StatusEmoji = value
		case "image_24":
			profile.Image24 = value
		case "image_32":
			profile.Image32 = value
		case "image_48":
			profile.Image48 = value
		case "image_72":
			profile.Image72 = value
		case "image_192":
			profile.Image192 = value
		case "image_512":
			profile.Image512 = value
		case "image_1024":
			profile.Image1024 = value
		}
	}
	if profileFields.StatusExpiration != nil {
		if *profileFields.StatusExpiration == 0 {
			profile.StatusExpiration = time.Time{}
		} else {
			profile.StatusExpiration = time.Unix(*profileFields.StatusExpiration, 0).UTC()
		}
	}
	user, err := h.Messages.SetUserProfile(r.Context(), principal.WorkspaceID, principal.UserID, targetID, profile)
	if err != nil {
		writeError(w, profileSetError(err))
		return
	}
	if profileFields.HasFields {
		if err := h.Messages.SetUserProfileFields(r.Context(), principal.WorkspaceID, principal.UserID, targetID, profileFields.Fields); err != nil {
			writeError(w, profileSetError(err))
			return
		}
	}
	responseProfile := slackobject.Profile(h.origin(r), user)
	if !principal.HasScope(auth.ScopeUsersReadEmail) {
		delete(responseProfile, "email")
	}
	customFields, err := h.profileFieldValues(r.Context(), principal.WorkspaceID, principal.UserID, targetID, false)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	responseProfile["fields"] = customFields
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": responseProfile})
}

// profileSetError names a users.profile.set failure with the codes its pinned
// enum declares: not_admin for a member naming someone else, and
// cannot_update_admin_user for an administrator naming an administrator.
func profileSetError(err error) string {
	switch {
	case errors.Is(err, domain.ErrInvalidProfile):
		return "invalid_profile"
	case errors.Is(err, domain.ErrNotWorkspaceAdmin):
		return "not_admin"
	case errors.Is(err, domain.ErrCannotUpdateAdminUser):
		return "cannot_update_admin_user"
	default:
		return mapServiceError(err, "user_not_found")
	}
}

func (h Handler) deleteUserPhoto(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeUsersProfileWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if refuseBotToken(w, principal) {
		return
	}
	if err := h.Messages.DeleteUserPhoto(r.Context(), principal.WorkspaceID, principal.UserID); err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) setUserPhoto(w http.ResponseWriter, r *http.Request) {
	r = promoteQueryToken(r)
	deferAuth := bodyOnlyToken(r)
	var principal auth.Principal
	var err error
	if !deferAuth {
		if principal, err = h.authenticate(r, auth.ScopeUsersProfileWrite); err != nil {
			writeAuthError(w, err)
			return
		}
	}
	spool, fields, _, mimeType, err := spoolUpload(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// Registered before the deferred authentication below, not after it: an
	// unauthenticated caller used to leave the spool file behind on every attempt.
	defer spool.release()
	if deferAuth {
		if principal, err = h.authenticate(withBearerToken(r, fields["token"]), auth.ScopeUsersProfileWrite); err != nil {
			writeAuthError(w, err)
			return
		}
	}
	if refuseBotToken(w, principal) {
		return
	}
	temporary := spool.file
	stat, err := temporary.Stat()
	if err != nil {
		writeError(w, "fatal_error")
		return
	}
	// The label on the part is not a reliable image type: slack-api-client
	// 1.49.0 labels it imageData/*, a wildcard, and Web API 8.0 sends a Buffer
	// as application/octet-stream. Anything that is not a concrete image/* type
	// is read from the bytes instead, and the message service still checks
	// that the bytes match an allow-listed image type. imageData/* used to be
	// taken for PNG, so a JPEG from the Java client was refused as a mismatch.
	if !concreteImageType(mimeType) {
		head := make([]byte, 512)
		read, readErr := io.ReadFull(temporary, head)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			writeError(w, "bad_image")
			return
		}
		mimeType = http.DetectContentType(head[:read])
		if _, err := temporary.Seek(0, io.SeekStart); err != nil {
			writeError(w, "fatal_error")
			return
		}
	}
	if stat.Size() > domain.MaxUserPhotoBytes {
		writeError(w, "too_large")
		return
	}
	// crop_w/crop_x/crop_y are declared but not implemented. Silently ignoring a
	// crop would return a differently framed image than the caller asked for while
	// claiming success, so the request is refused instead.
	for _, unsupported := range []string{"crop_w", "crop_x", "crop_y"} {
		if strings.TrimSpace(fields[unsupported]) != "" {
			writeError(w, "invalid_arg_name")
			return
		}
	}
	user, err := h.Messages.SetUserPhoto(r.Context(), principal.WorkspaceID, principal.UserID, mimeType, stat.Size(), temporary)
	if err != nil {
		// The service refuses bytes that are not an allow-listed image, or
		// that disagree with their declared type, as an invalid profile; the
		// pinned enum names that bad_image.
		if errors.Is(err, domain.ErrInvalidProfile) {
			writeError(w, "bad_image")
			return
		}
		writeError(w, mapServiceError(err, "not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": slackobject.Profile(h.origin(r), user)})
}

// concreteImageType reports whether a multipart part's label names one image
// type, as opposed to a wildcard, an absent type or a generic byte stream.
func concreteImageType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return false
	}
	return strings.HasPrefix(mediaType, "image/") && !strings.Contains(mediaType, "*")
}

// users.setActive is deprecated and non-functional in Slack. Preserve that
// contract explicitly instead of inventing a user-state mutation.
func (h Handler) usersSetActive(w http.ResponseWriter, r *http.Request) {
	if _, err := h.authenticate(r, auth.ScopeUsersWrite); err != nil {
		writeAuthError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// adminUserResponse renders the admin projection of a user: the user object,
// with the role and guest tier from the membership the admin listing already
// read, and whether the membership is active.
func adminUserResponse(origin string, value domain.AdminUser) map[string]any {
	user := value.User
	user.Role, user.Restricted, user.UltraRestricted, user.PrimaryOwner = value.Membership.Role, value.Membership.Restricted, value.Membership.UltraRestricted, value.Membership.PrimaryOwner
	result := slackobject.User(origin, user, true)
	result["is_active"] = value.Membership.Active
	return result
}

func (h Handler) conversationsList(w http.ResponseWriter, r *http.Request) {
	h.listConversations(w, r, false)
}

func (h Handler) usersConversations(w http.ResponseWriter, r *http.Request) {
	h.listConversations(w, r, true)
}

func (h Handler) listConversations(w http.ResponseWriter, r *http.Request, allowMember bool) {
	principal, err := h.authenticateConversation(r, conversationReadGrant)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// team_id selects the workspace of an organization-wide token, so it may
	// name only this one; see namesForeignTeam.
	if namesForeignTeam(fields, principal) {
		writeError(w, "invalid_arg_name")
		return
	}
	request, err := decodeConversationListFields(fields)
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	if len(request.Types) == 0 {
		// Both methods default `types` to public_channel. An absent argument
		// used to list every type, so a caller that named none received its
		// private channels and DMs as well.
		request.Types = []domain.ConversationType{domain.ConversationTypePublic}
	}
	// The listing is narrowed to the requested types the token may read, as
	// Slack does: a token holding channels:read and asking for public and
	// private channels gets the public ones. Only a request none of whose
	// types the token can read is refused, naming the scopes that would do.
	permitted := make([]domain.ConversationType, 0, len(request.Types))
	for _, kind := range request.Types {
		if conversationReadGrant.permits(principal, kind) {
			permitted = append(permitted, kind)
		}
	}
	if len(permitted) == 0 {
		if err := requireAnyScope(r, principal, conversationReadGrant.scopes(principal, request.Types...)...); err != nil {
			writeAuthError(w, err)
			return
		}
	}
	recordAcceptedScopes(r, conversationReadGrant.scopes(principal, request.Types...)...)
	request.Types = permitted
	// users.conversations lists the conversations one person belongs to, the
	// caller unless `user` names someone else. Leaving MemberUserID empty for
	// the caller listed every public channel in the workspace instead.
	if allowMember {
		request.MemberUserID = domain.UserID(strings.TrimSpace(fields["user"]))
		if request.MemberUserID == "" {
			request.MemberUserID = principal.UserID
		}
	}
	page, err := h.Messages.Conversations(r.Context(), principal.WorkspaceID, principal.UserID, request)
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	channels := make([]map[string]any, 0, len(page.Conversations))
	for _, conversation := range page.Conversations {
		channel := conversationResponse(conversation)
		// conversations.list reports each channel's size; the pinned
		// users.conversations schema says its objects carry neither
		// num_members nor is_member.
		if allowMember {
			delete(channel, "is_member")
		} else if !conversation.IsDirectOrGroup() {
			channel["num_members"] = conversation.NumMembers
		}
		channels = append(channels, channel)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channels": channels, "response_metadata": map[string]any{"next_cursor": page.NextCursor}, "has_more": page.HasMore})
}

func (h Handler) conversationMembers(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticateConversation(r, conversationReadGrant)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	if channel == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_cursor")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if _, ok := h.authorizedConversation(w, r, principal, conversationReadGrant, channel, "channel_not_found"); !ok {
		return
	}
	page, err := h.Messages.ConversationMembers(r.Context(), principal.WorkspaceID, principal.UserID, channel, request)
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	members := make([]string, 0, len(page.Users))
	for _, user := range page.Users {
		members = append(members, string(user.ID))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "members": members, "response_metadata": map[string]any{"next_cursor": page.NextCursor}, "has_more": page.HasMore})
}

func (h Handler) createConversation(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticateConversation(r, conversationWriteGrant, domain.ConversationTypePublic, domain.ConversationTypePrivate)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["name"]) == "" {
		// /conversations.create enumerates invalid_name_required, not invalid_arguments.
		writeError(w, "invalid_name_required")
		return
	}
	private, err := parseBoolField(fields["is_private"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	kind := domain.ConversationTypePublic
	if private {
		kind = domain.ConversationTypePrivate
	}
	if err := requireAnyScope(r, principal, conversationWriteGrant.scope(principal, kind)); err != nil {
		writeAuthError(w, err)
		return
	}
	conversation, err := h.Messages.CreateConversation(r.Context(), principal.WorkspaceID, principal.UserID, fields["name"], private, "")
	if err != nil {
		// The collision code belongs to the operation, not to the shared mapper:
		// a taken name reaches here as store.ErrAlreadyExists.
		writeError(w, mapServiceErrorExists(err, "name_taken", "name_taken"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": conversationResponse(conversation)})
}

func (h Handler) joinConversation(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticateConversationJoin(r, auth.ScopeChannelsJoin, auth.ScopeChannelsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	conversationID := strings.TrimSpace(fields["channel"])
	if conversationID == "" {
		writeError(w, "channel_not_found")
		return
	}
	conversation, err := h.Messages.JoinConversation(r.Context(), principal.WorkspaceID, principal.UserID, domain.ConversationID(conversationID))
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": conversationResponse(conversation)})
}

func (h Handler) authenticateConversationJoin(r *http.Request, botScope, userScope auth.Scope) (auth.Principal, error) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		return auth.Principal{}, err
	}
	// Slack grants this method differently by credential type: bot tokens use
	// channels:join, while user tokens use channels:write. Treating it like the
	// other conversation mutators and requiring channels:manage made an
	// official bot installation unable to join any public channel.
	needed := userScope
	if isBotPrincipal(principal) {
		needed = botScope
	}
	if err := requireAnyScope(r, principal, needed); err != nil {
		return auth.Principal{}, err
	}
	return principal, nil
}

func (h Handler) inviteConversation(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	// Every conversation type's write scope, plus the invite-only grants
	// Slack accepts for channels, is the family a token must hold one of.
	if err := requireAnyScope(r, principal, append(conversationWriteGrant.scopes(principal), auth.ScopeChannelsWriteInvites, auth.ScopeGroupsWriteInvites)...); err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	if channel == "" {
		writeError(w, "channel_not_found")
		return
	}
	conversation, err := h.Messages.ConversationInfo(r.Context(), principal.WorkspaceID, principal.UserID, channel)
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	if err := requireAnyScope(r, principal, inviteScopes(principal, conversation.Kind.OrPublic())...); err != nil {
		writeAuthError(w, err)
		return
	}
	if conversation.Archived {
		writeError(w, "is_archived")
		return
	}
	if conversation.IsDirectOrGroup() {
		writeError(w, "method_not_supported_for_channel_type")
		return
	}
	if strings.TrimSpace(fields["users"]) == "" {
		// /conversations.invite enumerates no_user for a missing users argument.
		writeError(w, "no_user")
		return
	}
	rawUsers := strings.Split(fields["users"], ",")
	if len(rawUsers) > domain.MaxChannelInvitees {
		writeError(w, "too_many_users")
		return
	}
	users := make([]domain.UserID, 0)
	seen := make(map[domain.UserID]struct{})
	for _, raw := range rawUsers {
		user := domain.UserID(strings.TrimSpace(raw))
		if user == "" {
			writeError(w, "invalid_array_arg")
			return
		}
		if _, exists := seen[user]; exists {
			continue
		}
		seen[user] = struct{}{}
		users = append(users, user)
	}
	force, err := parseBoolField(fields["force"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	valid, failures, err := h.conversationInviteCandidates(r, principal, channel, users)
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	if len(failures) != 0 && (!force || len(valid) == 0) {
		items := make([]map[string]any, 0, len(failures))
		for _, failure := range failures {
			items = append(items, map[string]any{
				"user": failure.UserID, "ok": false, "error": failure.Reason,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "error": failures[0].Reason, "errors": items,
		})
		return
	}
	conversation, err = h.Messages.InviteConversationMembers(r.Context(), principal.WorkspaceID, principal.UserID, channel, valid)
	if err != nil {
		writeError(w, mapServiceErrorExists(err, "channel_not_found", "already_in_channel"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": conversationResponse(conversation)})
}

type conversationInviteFailure struct {
	UserID domain.UserID
	Reason string
}

func (h Handler) conversationInviteCandidates(r *http.Request, principal auth.Principal, channel domain.ConversationID, users []domain.UserID) ([]domain.UserID, []conversationInviteFailure, error) {
	members := make(map[domain.UserID]struct{})
	request := domain.PageRequest{Limit: 200}
	for {
		page, err := h.Messages.ConversationMembers(r.Context(), principal.WorkspaceID, principal.UserID, channel, request)
		if err != nil {
			return nil, nil, err
		}
		for _, user := range page.Users {
			members[user.ID] = struct{}{}
		}
		if !page.HasMore || page.NextCursor == "" || page.NextCursor == request.Cursor {
			break
		}
		request.Cursor = page.NextCursor
	}

	valid := make([]domain.UserID, 0, len(users))
	failures := make([]conversationInviteFailure, 0)
	for _, targetID := range users {
		reason := ""
		switch {
		case targetID == principal.UserID:
			reason = "cant_invite_self"
		default:
			if target, err := h.Messages.UserInfo(r.Context(), principal.WorkspaceID, principal.UserID, targetID); err != nil || target.Deleted {
				// A deactivated account cannot join a conversation; UserInfo
				// describes it, so the refusal is made here.
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return nil, nil, err
				}
				reason = "user_not_found"
			} else if _, exists := members[targetID]; exists {
				reason = "already_in_channel"
			}
		}
		if reason != "" {
			failures = append(failures, conversationInviteFailure{UserID: targetID, Reason: reason})
			continue
		}
		valid = append(valid, targetID)
	}
	return valid, failures, nil
}

// inviteScopes is what conversations.invite accepts for a conversation of
// kind: the conversation write grant, or for a channel the narrower
// invite-only scope.
func inviteScopes(principal auth.Principal, kind domain.ConversationType) []auth.Scope {
	scopes := []auth.Scope{conversationWriteGrant.scope(principal, kind)}
	switch kind.OrPublic() {
	case domain.ConversationTypePublic:
		scopes = append(scopes, auth.ScopeChannelsWriteInvites)
	case domain.ConversationTypePrivate:
		scopes = append(scopes, auth.ScopeGroupsWriteInvites)
	}
	return scopes
}

func principalHasAnyScope(principal auth.Principal, scopes ...auth.Scope) bool {
	for _, scope := range scopes {
		if principal.HasScope(scope) {
			return true
		}
	}
	return false
}

func (h Handler) leaveConversation(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticateConversation(r, conversationWriteGrant)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["channel"]) == "" {
		writeError(w, "channel_not_found")
		return
	}
	conversation := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	info, ok := h.authorizedConversation(w, r, principal, conversationWriteGrant, conversation, "channel_not_found")
	if !ok {
		return
	}
	if info.IsDirectOrGroup() {
		writeError(w, "method_not_supported_for_channel_type")
		return
	}
	if err := h.Messages.LeaveConversation(r.Context(), principal.WorkspaceID, principal.UserID, conversation); err != nil {
		switch {
		case errors.Is(err, domain.ErrCannotLeaveDefault):
			writeError(w, "cant_leave_general")
		case errors.Is(err, domain.ErrConversationArchived):
			writeError(w, "is_archived")
		case errors.Is(err, domain.ErrNotInConversation):
			// The pinned success schema: leaving a channel you are not in
			// succeeds and says so, rather than failing.
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "not_in_channel": true})
		default:
			writeError(w, mapServiceError(err, "channel_not_found"))
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) kickConversation(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticateConversation(r, conversationWriteGrant)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	target := domain.UserID(strings.TrimSpace(fields["user"]))
	if channel == "" {
		writeError(w, "channel_not_found")
		return
	}
	if target == "" {
		writeError(w, "user_not_found")
		return
	}
	if _, ok := h.authorizedConversation(w, r, principal, conversationWriteGrant, channel, "channel_not_found"); !ok {
		return
	}
	if err := h.Messages.KickConversationMember(r.Context(), principal.WorkspaceID, principal.UserID, channel, target); err != nil {
		switch {
		case errors.Is(err, domain.ErrCannotKickSelf):
			writeError(w, "cant_kick_self")
		case errors.Is(err, domain.ErrCannotKickFromDefault):
			writeError(w, "cant_kick_from_general")
		case errors.Is(err, domain.ErrInvalidConversation):
			writeError(w, "method_not_supported_for_channel_type")
		default:
			writeError(w, mapServiceError(err, "channel_not_found"))
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) renameConversation(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticateConversation(r, conversationWriteGrant)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	name := fields["name"]
	if channel == "" {
		writeError(w, "channel_not_found")
		return
	}
	if strings.TrimSpace(name) == "" {
		writeError(w, "invalid_name_required")
		return
	}
	info, ok := h.authorizedConversation(w, r, principal, conversationWriteGrant, channel, "channel_not_found")
	if !ok {
		return
	}
	if info.IsDirectOrGroup() {
		writeError(w, "method_not_supported_for_channel_type")
		return
	}
	conversation, err := h.Messages.RenameConversation(r.Context(), principal.WorkspaceID, principal.UserID, channel, name)
	if err != nil {
		writeError(w, mapServiceErrorExists(err, "channel_not_found", "name_taken"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": conversationResponse(conversation)})
}

func (h Handler) setConversationTopic(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticateConversation(r, conversationWriteGrant)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	if channel == "" {
		writeError(w, "channel_not_found")
		return
	}
	if _, present := fields["topic"]; !present {
		writeError(w, "invalid_arg_name")
		return
	}
	if _, ok := h.authorizedConversation(w, r, principal, conversationWriteGrant, channel, "channel_not_found"); !ok {
		return
	}
	conversation, err := h.Messages.SetConversationTopic(r.Context(), principal.WorkspaceID, principal.UserID, channel, fields["topic"])
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrConversationArchived):
			writeError(w, "is_archived")
		case errors.Is(err, domain.ErrConversationTextTooLong):
			writeError(w, "too_long")
		default:
			writeError(w, mapServiceError(err, "channel_not_found"))
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": conversationResponse(conversation)})
}

func (h Handler) setConversationPurpose(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticateConversation(r, conversationWriteGrant)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	if channel == "" {
		writeError(w, "channel_not_found")
		return
	}
	if _, present := fields["purpose"]; !present {
		writeError(w, "invalid_arg_name")
		return
	}
	if _, ok := h.authorizedConversation(w, r, principal, conversationWriteGrant, channel, "channel_not_found"); !ok {
		return
	}
	conversation, err := h.Messages.SetConversationPurpose(r.Context(), principal.WorkspaceID, principal.UserID, channel, fields["purpose"])
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrConversationArchived):
			writeError(w, "is_archived")
		case errors.Is(err, domain.ErrConversationTextTooLong):
			writeError(w, "too_long")
		default:
			writeError(w, mapServiceError(err, "channel_not_found"))
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": conversationResponse(conversation)})
}

func (h Handler) archiveConversation(w http.ResponseWriter, r *http.Request) {
	ok, err := h.changeConversationArchived(w, r, true)
	if !ok {
		return
	}
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case errors.Is(err, domain.ErrConversationAlreadyArchived):
		writeError(w, "already_archived")
	case errors.Is(err, domain.ErrCannotArchiveDefault):
		writeError(w, "cant_archive_general")
	case errors.Is(err, domain.ErrInvalidConversation):
		writeError(w, "method_not_supported_for_channel_type")
	default:
		writeError(w, mapServiceError(err, "channel_not_found"))
	}
}

func (h Handler) unarchiveConversation(w http.ResponseWriter, r *http.Request) {
	ok, err := h.changeConversationArchived(w, r, false)
	if !ok {
		return
	}
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case errors.Is(err, domain.ErrConversationNotArchived):
		writeError(w, "not_archived")
	case errors.Is(err, domain.ErrInvalidConversation):
		writeError(w, "method_not_supported_for_channel_type")
	default:
		writeError(w, mapServiceError(err, "channel_not_found"))
	}
}

func (h Handler) closeConversation(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticateConversation(r, conversationWriteGrant)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	if channel == "" {
		writeError(w, "channel_not_found")
		return
	}
	conversation, ok := h.authorizedConversation(w, r, principal, conversationWriteGrant, channel, "channel_not_found")
	if !ok {
		return
	}
	if !conversation.IsDirectOrGroup() {
		writeError(w, "method_not_supported_for_channel_type")
		return
	}
	if err := h.Messages.LeaveConversation(r.Context(), principal.WorkspaceID, principal.UserID, channel); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "no_op": true, "already_closed": true})
			return
		}
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) changeConversationArchived(w http.ResponseWriter, r *http.Request, archived bool) (bool, error) {
	principal, err := h.authenticateConversation(r, conversationWriteGrant)
	if err != nil {
		writeAuthError(w, err)
		return false, nil
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return false, nil
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	if channel == "" {
		writeError(w, "channel_not_found")
		return false, nil
	}
	if _, ok := h.authorizedConversation(w, r, principal, conversationWriteGrant, channel, "channel_not_found"); !ok {
		return false, nil
	}
	_, err = h.Messages.SetConversationArchived(r.Context(), principal.WorkspaceID, principal.UserID, channel, archived)
	return true, err
}

// directConversationUsers names the users a conversations.open of an existing
// IM or MPIM stands for: its members other than the caller, or the caller
// alone for a self-DM. A conversation the caller cannot see is
// channel_not_found; a channel that is not a direct conversation is
// method_not_supported_for_channel_type, as the pinned enum names it.
func (h Handler) directConversationUsers(r *http.Request, principal auth.Principal, channelID domain.ConversationID) (string, string) {
	conversation, err := h.Messages.ConversationInfo(r.Context(), principal.WorkspaceID, principal.UserID, channelID)
	if err != nil {
		return "", mapServiceError(err, "channel_not_found")
	}
	if conversation.Kind != domain.ConversationTypeIM && conversation.Kind != domain.ConversationTypeMPIM {
		return "", "method_not_supported_for_channel_type"
	}
	page, err := h.Messages.ConversationMembers(r.Context(), principal.WorkspaceID, principal.UserID, channelID, domain.PageRequest{Limit: 10})
	if err != nil {
		return "", mapServiceError(err, "channel_not_found")
	}
	others := make([]string, 0, len(page.Users))
	member := false
	for _, user := range page.Users {
		if user.ID == principal.UserID {
			member = true
			continue
		}
		others = append(others, string(user.ID))
	}
	if !member {
		return "", "channel_not_found"
	}
	if len(others) == 0 {
		others = append(others, string(principal.UserID))
	}
	return strings.Join(others, ","), ""
}

func (h Handler) openConversation(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticateConversation(r, conversationWriteGrant, domain.ConversationTypeIM, domain.ConversationTypeMPIM)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	rawUsers := strings.TrimSpace(fields["users"])
	if rawUsers == "" {
		channelID := domain.ConversationID(strings.TrimSpace(fields["channel"]))
		if channelID == "" {
			// /conversations.open enumerates users_list_not_supplied.
			writeError(w, "users_list_not_supplied")
			return
		}
		// "Resume a conversation by supplying an im or mpim's ID": the
		// conversation's own members are the users an open names, so the
		// resume is the same open — it reopens a closed DM and reports
		// already_open for an open one.
		resumed, failure := h.directConversationUsers(r, principal, channelID)
		if failure != "" {
			writeError(w, failure)
			return
		}
		rawUsers = resumed
	}
	users := make([]domain.UserID, 0)
	seen := make(map[domain.UserID]struct{})
	for _, raw := range strings.Split(rawUsers, ",") {
		user := domain.UserID(strings.TrimSpace(raw))
		if user == "" {
			writeError(w, "invalid_array_arg")
			return
		}
		if _, exists := seen[user]; exists {
			continue
		}
		seen[user] = struct{}{}
		users = append(users, user)
	}
	// One other person is a direct message and more is a group direct
	// message; each takes its own write scope.
	kind := domain.ConversationTypeIM
	others := 0
	for _, user := range users {
		if user != principal.UserID {
			others++
		}
	}
	if others > 1 {
		kind = domain.ConversationTypeMPIM
	}
	if err := requireAnyScope(r, principal, conversationWriteGrant.scope(principal, kind)); err != nil {
		writeAuthError(w, err)
		return
	}
	returnIM, err := parseBoolField(fields["return_im"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	opening, err := h.Messages.OpenConversation(r.Context(), principal.WorkspaceID, principal.UserID, users)
	if err != nil {
		if errors.Is(err, domain.ErrInvalidConversation) && len(users) > 8 {
			writeError(w, "too_many_users")
			return
		}
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	// Slack answers a one-to-one open with the IM's identifier alone unless
	// return_im asks for the full object; a group DM is always described.
	channel := conversationResponse(opening.Conversation)
	if opening.Conversation.Kind == domain.ConversationTypeIM && !returnIM {
		channel = map[string]any{"id": opening.Conversation.ID}
	}
	response := map[string]any{"ok": true, "channel": channel}
	if opening.AlreadyOpen {
		response["no_op"], response["already_open"] = true, true
	}
	writeJSON(w, http.StatusOK, response)
}

func (h Handler) markConversation(w http.ResponseWriter, r *http.Request) {
	// conversations.mark moves the caller's read cursor, so it takes the
	// conversation write grant for the conversation's type, not a history
	// read scope.
	principal, err := h.authenticateConversation(r, conversationWriteGrant)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel, timestamp := strings.TrimSpace(fields["channel"]), strings.TrimSpace(fields["ts"])
	if channel == "" {
		writeError(w, "channel_not_found")
		return
	}
	if _, err := domain.ParseMessageTimestamp(domain.MessageTimestamp(timestamp)); err != nil {
		// /conversations.mark enumerates invalid_timestamp, for a missing ts
		// and a malformed one alike.
		writeError(w, "invalid_timestamp")
		return
	}
	if _, ok := h.authorizedConversation(w, r, principal, conversationWriteGrant, domain.ConversationID(channel), "channel_not_found"); !ok {
		return
	}
	cursor, err := h.Messages.MarkRead(r.Context(), principal.WorkspaceID, principal.UserID, domain.ConversationID(channel), domain.MessageTimestamp(timestamp))
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": cursor.Conversation, "ts": cursor.LastRead})
}

func (h Handler) addReaction(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeReactionsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if reactionsAddFileItem(w, fields) {
		return
	}
	channel, timestamp, name, err := normalizeReactionFields(fields)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if err := h.Messages.AddReaction(r.Context(), principal.WorkspaceID, principal.UserID, channel, timestamp, name); err != nil {
		// /reactions.add is the one pinned enum that declares already_reacted.
		writeError(w, mapServiceErrorExists(err, "message_not_found", "already_reacted"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) removeReaction(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeReactionsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if h.reactionsRemoveFileItem(w, r, principal, fields) {
		return
	}
	channel, timestamp, name, err := normalizeReactionFields(fields)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if err := h.Messages.RemoveReaction(r.Context(), principal.WorkspaceID, principal.UserID, channel, timestamp, name); err != nil {
		writeError(w, mapServiceError(err, "message_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) getReactions(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeReactionsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if h.reactionsGetFileItem(w, r, principal, fields) {
		return
	}
	channel, timestamp, err := normalizeReactionTarget(fields)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// Slack answers the item itself — type, channel and the whole message
	// with its reactions — not a bare reactions array. `full` asks for the
	// complete user list, which this projection always carries, and the
	// method has no pagination to decode.
	message, err := h.Messages.MessageAt(r.Context(), principal.WorkspaceID, principal.UserID, channel, timestamp)
	if err != nil {
		writeError(w, mapServiceError(err, "message_not_found"))
		return
	}
	projected, err := h.projectMessage(r, principal, message)
	if err != nil {
		writeError(w, mapServiceError(err, "message_not_found"))
		return
	}
	projected["permalink"] = h.permalink(r, message)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "type": "message", "channel": channel, "message": projected})
}

func (h Handler) listUserReactions(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeReactionsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	requested := strings.TrimSpace(fields["user"])
	if requested != "" && requested != string(principal.UserID) {
		// /reactions.list declares no_permission; `not_authorized` belongs to
		// /conversations.rename and is not in this enum.
		writeError(w, "no_permission")
		return
	}
	if namesForeignTeam(fields, principal) {
		writeError(w, "invalid_arg_name")
		return
	}
	// reactions.list pages two ways, as stars.list does: cursor/limit, and
	// the legacy count/page its paging object describes. A caller naming
	// either legacy argument and neither cursor argument gets legacy paging.
	// count and page used to be ignored, so every legacy page was the first
	// and a legacy paginator never reached the end.
	legacy := strings.TrimSpace(fields["cursor"]) == "" && strings.TrimSpace(fields["limit"]) == "" &&
		(strings.TrimSpace(fields["count"]) != "" || strings.TrimSpace(fields["page"]) != "")
	var request domain.PageRequest
	pageNumberWanted := 1
	if legacy {
		count, countErr := clampLimit(fields["count"], 100, 1000)
		if countErr == nil {
			pageNumberWanted, countErr = pageNumber(fields["page"])
		}
		if countErr != nil {
			writeDecodeError(w, countErr)
			return
		}
		if pageNumberWanted > maxStarPages {
			writeError(w, "invalid_arg_name")
			return
		}
		request = domain.PageRequest{Limit: count}
	} else if request, err = decodeListRequestFields(fields, "invalid_arg_name"); err != nil {
		writeDecodeError(w, err)
		return
	}
	// A legacy page past the first is reached by walking the keyset from the
	// start, bounded like stars.list's.
	var page domain.UserReactionPage
	for current := 1; ; current++ {
		page, err = h.Messages.UserReactions(r.Context(), principal.WorkspaceID, principal.UserID, request)
		if err != nil {
			// /reactions.list declares user_not_found, not team_not_found.
			writeError(w, mapServiceError(err, "user_not_found"))
			return
		}
		if current >= pageNumberWanted {
			break
		}
		if !page.HasMore {
			page.Items, page.HasMore, page.NextCursor = nil, false, ""
			break
		}
		request.Cursor = page.NextCursor
	}
	// Slack lists one item per message, carrying every reaction on it. The
	// store pages by message and returns each message's reaction rows
	// together (domain.UserReactionPage), so the rows collapse into one item
	// here and a message never repeats on the next page. Each conversation's
	// messages are projected in one batch.
	type reactedMessage struct {
		conversation domain.ConversationID
		message      domain.Message
	}
	ordered := make([]reactedMessage, 0, len(page.Items))
	seen := make(map[domain.MessageID]struct{}, len(page.Items))
	byConversation := make(map[domain.ConversationID][]domain.Message)
	for _, item := range page.Items {
		if _, duplicate := seen[item.Message.ID]; duplicate {
			continue
		}
		seen[item.Message.ID] = struct{}{}
		ordered = append(ordered, reactedMessage{conversation: item.Conversation, message: item.Message})
		byConversation[item.Conversation] = append(byConversation[item.Conversation], item.Message)
	}
	projected := make(map[domain.MessageID]map[string]any, len(ordered))
	for conversation, messages := range byConversation {
		rendered, err := h.projectMessages(r, principal, conversation, messages)
		if err != nil {
			writeError(w, mapServiceError(err, "user_not_found"))
			return
		}
		for index, message := range messages {
			rendered[index]["permalink"] = h.permalink(r, message)
			projected[message.ID] = rendered[index]
		}
	}
	items := make([]map[string]any, 0, len(ordered))
	for _, item := range ordered {
		items = append(items, map[string]any{"type": "message", "channel": item.conversation, "message": projected[item.message.ID]})
	}
	body := map[string]any{"ok": true, "items": items, "response_metadata": map[string]any{"next_cursor": page.NextCursor}, "has_more": page.HasMore}
	if legacy {
		body["paging"] = legacyPaging(request.Limit, pageNumberWanted, page.Total)
	}
	writeJSON(w, http.StatusOK, body)
}

func (h Handler) addBookmark(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeBookmarksWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	if channel == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	bookmark, err := h.Messages.AddBookmark(r.Context(), principal.WorkspaceID, principal.UserID, channel, fields["title"], domain.BookmarkType(fields["type"]), fields["link"], fields["emoji"], fields["entity_id"], fields["access_level"], fields["parent_id"])
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bookmark": bookmarkResponse(bookmark)})
}

func (h Handler) editBookmark(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeBookmarksWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	id := domain.BookmarkID(strings.TrimSpace(fields["bookmark_id"]))
	if channel == "" || id == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	_, titleSet := fields["title"]
	_, linkSet := fields["link"]
	_, emojiSet := fields["emoji"]
	bookmark, err := h.Messages.EditBookmark(r.Context(), principal.WorkspaceID, principal.UserID, channel, id, domain.BookmarkUpdate{Title: fields["title"], Link: fields["link"], Emoji: fields["emoji"], SetTitle: titleSet, SetLink: linkSet, SetEmoji: emojiSet})
	if err != nil {
		writeError(w, mapServiceError(err, "bookmark_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bookmark": bookmarkResponse(bookmark)})
}

func (h Handler) listBookmarks(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeBookmarksRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	if channel == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	bookmarks, err := h.Messages.Bookmarks(r.Context(), principal.WorkspaceID, principal.UserID, channel)
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	items := make([]map[string]any, 0, len(bookmarks))
	for _, bookmark := range bookmarks {
		items = append(items, bookmarkResponse(bookmark))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bookmarks": items})
}

func (h Handler) removeBookmark(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeBookmarksWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	id := domain.BookmarkID(strings.TrimSpace(fields["bookmark_id"]))
	if channel == "" || id == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.RemoveBookmark(r.Context(), principal.WorkspaceID, principal.UserID, channel, id); err != nil {
		writeError(w, mapServiceError(err, "bookmark_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func bookmarkResponse(bookmark domain.Bookmark) map[string]any {
	return map[string]any{"id": bookmark.ID, "channel_id": bookmark.Conversation, "title": bookmark.Title, "type": bookmark.Type, "link": bookmark.Link, "emoji": bookmark.Emoji, "entity_id": bookmark.EntityID, "access_level": bookmark.AccessLevel, "parent_id": bookmark.ParentID, "date_created": bookmark.CreatedAt.Unix(), "date_updated": bookmark.UpdatedAt.Unix(), "last_updated_by_user_id": bookmark.UpdatedBy}
}

func (h Handler) addPin(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopePinsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if pinsAddFileItem(w, fields) {
		return
	}
	channel, timestamp, err := normalizeReactionTarget(fields)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if err := h.Messages.AddPin(r.Context(), principal.WorkspaceID, principal.UserID, channel, timestamp); err != nil {
		// /pins.add declares already_pinned and does not declare already_reacted.
		writeError(w, mapServiceErrorExists(err, "message_not_found", "already_pinned"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) removePin(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopePinsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if h.pinsRemoveFileItem(w, r, principal, fields) {
		return
	}
	channel, timestamp, err := normalizeReactionTarget(fields)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if err := h.Messages.RemovePin(r.Context(), principal.WorkspaceID, principal.UserID, channel, timestamp); err != nil {
		writeError(w, mapServiceError(err, "message_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) listPins(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopePinsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	if channel == "" {
		writeError(w, "channel_not_found")
		return
	}
	limit, err := clampLimit(fields["limit"], 100, 200)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	cursor, err := decodeCursor(fields["cursor"], "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	pins, next, hasMore, err := h.Messages.Pins(r.Context(), principal.WorkspaceID, principal.UserID, channel, domain.PageRequest{Limit: limit, Cursor: cursor})
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	// Each item carries the whole pinned message, with its permalink and
	// pinned_to, as Slack's does; it used to carry only {"id": ...}, the
	// repository's internal identifier, which no Slack client can use.
	pinned := make([]domain.Message, 0, len(pins))
	for _, pin := range pins {
		pinned = append(pinned, pin.Item)
	}
	messages, err := h.projectMessages(r, principal, channel, pinned)
	if err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	items := make([]map[string]any, 0, len(pins))
	for index, pin := range pins {
		messages[index]["permalink"] = h.permalink(r, pin.Item)
		items = append(items, map[string]any{"type": "message", "channel": channel, "message": messages[index], "created": pin.CreatedAt.Unix(), "created_by": pin.UserID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items, "has_more": hasMore, "response_metadata": map[string]string{"next_cursor": string(next)}})
}

func (h Handler) addStar(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeStarsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if refuseBotToken(w, principal) {
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// This system stars messages and channels. stars.add/remove enumerate
	// file_not_found and file_comment_not_found for the file forms, so a
	// request naming a file is rejected with the code for the thing that cannot
	// be found rather than with a generic argument error.
	if strings.TrimSpace(fields["file"]) != "" {
		writeError(w, "file_not_found")
		return
	}
	if strings.TrimSpace(fields["file_comment"]) != "" {
		writeError(w, "file_comment_not_found")
		return
	}
	channel, timestamp, err := normalizeStarTarget(fields)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// A channel nobody can see is channel_not_found; it used to be reported
	// as message_not_found, naming the wrong missing thing.
	if _, err := h.Messages.ConversationInfo(r.Context(), principal.WorkspaceID, principal.UserID, channel); err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	if err := h.Messages.AddStar(r.Context(), principal.WorkspaceID, principal.UserID, channel, timestamp); err != nil {
		// /stars.add declares already_starred.
		writeError(w, mapServiceErrorExists(err, "message_not_found", "already_starred"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) removeStar(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeStarsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if refuseBotToken(w, principal) {
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// This system stars messages and channels. stars.add/remove enumerate
	// file_not_found and file_comment_not_found for the file forms, so a
	// request naming a file is rejected with the code for the thing that cannot
	// be found rather than with a generic argument error.
	if strings.TrimSpace(fields["file"]) != "" {
		writeError(w, "file_not_found")
		return
	}
	if strings.TrimSpace(fields["file_comment"]) != "" {
		writeError(w, "file_comment_not_found")
		return
	}
	channel, timestamp, err := normalizeStarTarget(fields)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// A channel nobody can see is channel_not_found; it used to be reported
	// as message_not_found, naming the wrong missing thing.
	if _, err := h.Messages.ConversationInfo(r.Context(), principal.WorkspaceID, principal.UserID, channel); err != nil {
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	if err := h.Messages.RemoveStar(r.Context(), principal.WorkspaceID, principal.UserID, channel, timestamp); err != nil {
		// domain.ErrNotStarred is the pinned not_starred.
		writeError(w, mapServiceError(err, "message_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) listStars(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeStarsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if refuseBotToken(w, principal) {
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// stars.list pages two ways: cursor/limit, and the legacy count/page its
	// paging object describes. A caller naming either cursor argument gets
	// cursor paging; otherwise count and page choose the page.
	cursorMode := strings.TrimSpace(fields["cursor"]) != "" || strings.TrimSpace(fields["limit"]) != ""
	var (
		limit, count, page int
		cursor             domain.Cursor
	)
	if cursorMode {
		if limit, err = clampLimit(fields["limit"], 100, 1000); err == nil {
			cursor, err = decodeCursor(fields["cursor"], "invalid_arg_name")
		}
		count, page = limit, 1
	} else {
		if count, err = clampLimit(fields["count"], 100, 1000); err == nil {
			page, err = pageNumber(fields["page"])
		}
		limit = count
	}
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if page > maxStarPages {
		writeError(w, "invalid_arg_name")
		return
	}
	// A page past the first is reached by walking the keyset from the start;
	// it is bounded by maxStarPages.
	var starred domain.StarPage
	for current := 1; ; current++ {
		starred, err = h.Messages.Stars(r.Context(), principal.WorkspaceID, principal.UserID, domain.PageRequest{Limit: limit, Cursor: cursor})
		if err != nil {
			writeError(w, mapServiceError(err, "fatal_error"))
			return
		}
		if current >= page {
			break
		}
		if !starred.HasMore {
			starred.Stars, starred.HasMore, starred.NextCursor = nil, false, ""
			break
		}
		cursor = starred.NextCursor
	}
	result := make([]map[string]any, 0, len(starred.Stars))
	for _, item := range starred.Stars {
		if item.IsChannel() {
			result = append(result, map[string]any{"type": "channel", "channel": item.Conversation, "date_create": item.CreatedAt.Unix()})
			continue
		}
		result = append(result, map[string]any{"type": "message", "channel": item.Conversation, "date_create": item.CreatedAt.Unix(), "message": messageResponse(h.origin(r), item.Message)})
	}
	// paging describes the whole set: total is every star the member has and
	// pages how many pages of this size hold them. It used to report the
	// length of the page as the total.
	pages := 1
	if starred.Total > 0 {
		pages = (starred.Total + count - 1) / count
	}
	paging := map[string]any{"per_page": count, "page": page, "total": starred.Total, "pages": pages}
	body := map[string]any{"ok": true, "items": result, "paging": paging}
	if cursorMode && starred.HasMore {
		body["response_metadata"] = map[string]string{"next_cursor": string(starred.NextCursor)}
	}
	writeJSON(w, http.StatusOK, body)
}

// maxStarPages bounds stars.list's page walk.
const maxStarPages = 100

// reminderResponse is Slack's reminder object. The reminders.list and
// reminders.info references say only non-recurring reminders have time and
// complete_ts: a recurring reminder has no single due instant to report and
// cannot be completed (reminders.complete answers cannot_complete_recurring).
// An active non-recurring reminder carries complete_ts=0, as the references'
// examples do.
func reminderResponse(reminder domain.Reminder) map[string]any {
	response := map[string]any{"id": reminder.ID, "creator": reminder.Creator, "user": reminder.User, "text": reminder.Text, "recurring": reminder.Recurring}
	if !reminder.Recurring {
		response["time"] = reminder.Time.Unix()
		response["complete_ts"] = int64(0)
		if !reminder.CompleteAt.IsZero() {
			response["complete_ts"] = reminder.CompleteAt.Unix()
		}
	}
	return response
}

func (h Handler) createCanvas(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeCanvasesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	canvas, err := h.Messages.CreateCanvas(r.Context(), principal.WorkspaceID, principal.UserID, fields["title"], fields["document_content"], domain.ConversationID(strings.TrimSpace(fields["channel_id"])))
	if err != nil {
		writeError(w, mapServiceError(err, "canvas_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "canvas_id": canvas.ID})
}

func (h Handler) createConversationCanvas(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeCanvasesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channelID := domain.ConversationID(strings.TrimSpace(fields["channel_id"]))
	if channelID == "" {
		writeError(w, "invalid_arguments")
		return
	}
	canvas, err := h.Messages.CreateConversationCanvas(r.Context(), principal.WorkspaceID, principal.UserID, channelID, fields["title"], fields["document_content"])
	if err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			writeError(w, "channel_canvas_already_exists")
			return
		}
		writeError(w, mapServiceError(err, "channel_canvas_creation_failed"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "canvas_id": canvas.ID})
}

func (h Handler) editCanvas(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeCanvasesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["canvas_id"]) == "" || strings.TrimSpace(fields["changes"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.EditCanvas(r.Context(), principal.WorkspaceID, principal.UserID, domain.CanvasID(strings.TrimSpace(fields["canvas_id"])), fields["changes"]); err != nil {
		writeError(w, mapServiceError(err, "canvas_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) deleteCanvas(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeCanvasesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["canvas_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.DeleteCanvas(r.Context(), principal.WorkspaceID, principal.UserID, domain.CanvasID(strings.TrimSpace(fields["canvas_id"]))); err != nil {
		writeError(w, mapServiceError(err, "canvas_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) setCanvasAccess(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeCanvasesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["canvas_id"]) == "" || strings.TrimSpace(fields["access_level"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.SetCanvasAccess(r.Context(), principal.WorkspaceID, principal.UserID, domain.CanvasID(strings.TrimSpace(fields["canvas_id"])), domain.AccessLevel(strings.TrimSpace(fields["access_level"])), parseIDList[domain.ConversationID](fields["channel_ids"]), parseIDList[domain.UserID](fields["user_ids"])); err != nil {
		writeError(w, mapServiceError(err, "canvas_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) deleteCanvasAccess(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeCanvasesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["canvas_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.DeleteCanvasAccess(r.Context(), principal.WorkspaceID, principal.UserID, domain.CanvasID(strings.TrimSpace(fields["canvas_id"])), parseIDList[domain.ConversationID](fields["channel_ids"]), parseIDList[domain.UserID](fields["user_ids"])); err != nil {
		writeError(w, mapServiceError(err, "canvas_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) lookupCanvasSections(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeCanvasesRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["canvas_id"]) == "" || strings.TrimSpace(fields["criteria"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	sections, err := h.Messages.LookupCanvasSections(r.Context(), principal.WorkspaceID, principal.UserID, domain.CanvasID(strings.TrimSpace(fields["canvas_id"])), fields["criteria"])
	if err != nil {
		writeError(w, mapServiceError(err, "canvas_not_found"))
		return
	}
	result := make([]map[string]string, 0, len(sections))
	for _, section := range sections {
		result = append(result, map[string]string{"id": section.ID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sections": result})
}

func (h Handler) addReminder(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeRemindersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	textValue := strings.TrimSpace(fields["text"])
	if textValue == "" {
		// /reminders.add enumerates cannot_parse for a time or text it cannot read.
		writeError(w, "cannot_parse")
		return
	}
	actor, err := h.Messages.UserInfo(r.Context(), principal.WorkspaceID, principal.UserID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	// Match the profile-first zone used by search and Slackbot. A failed
	// preferences read must not silently schedule a reminder in UTC.
	location, err := time.LoadLocation(actor.Profile.Timezone)
	if actor.Profile.Timezone == "" || err != nil {
		notifications, err := h.Messages.WorkspaceNotificationPreferences(r.Context(), principal.WorkspaceID, principal.UserID)
		if err != nil {
			writeError(w, mapServiceError(err, "fatal_error"))
			return
		}
		location, err = time.LoadLocation(notifications.Schedule.TimeZone)
		if err != nil {
			writeError(w, "cannot_parse")
			return
		}
	}
	preferences, err := h.Messages.MemberPreferences(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	schedule, err := reminderSchedule(fields["time"], time.Now().UTC(), location, domain.ReminderDefaultClock(preferences))
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// recurrence says how the reminder repeats, in place of a phrase in time
	// such as "every Thursday"; time then gives the first occurrence.
	if raw := strings.TrimSpace(fields["recurrence"]); raw != "" {
		// The object replaces any recurrence the phrase named, and with it the
		// anchor that phrase positioned its series by.
		schedule.Anchor = time.Time{}
		schedule.Recurrence, schedule.Weekdays, err = reminderRecurrence(raw)
		if err != nil {
			writeDecodeError(w, err)
			return
		}
	}
	targetID := domain.UserID(strings.TrimSpace(fields["user"]))
	// Slack marks the user argument no longer supported for user tokens. Its
	// current page separately notes a bot-token exception, so preserve that
	// explicit token distinction instead of accepting the obsolete path for
	// every credential.
	if targetID != "" && targetID != principal.UserID && (!principal.TokenType.IsBot() || actor.Restricted || actor.UltraRestricted) {
		writeError(w, "cannot_add_others")
		return
	}
	if targetID != "" && targetID != principal.UserID && schedule.Recurrence != domain.ReminderOnce {
		writeError(w, "cannot_add_others_recurring")
		return
	}
	if targetID == domain.SlackbotUserID {
		writeError(w, "cannot_add_slackbot")
		return
	}
	recipient := actor
	if targetID != "" && targetID != actor.ID {
		recipient, err = h.Messages.UserInfo(r.Context(), principal.WorkspaceID, principal.UserID, targetID)
		if err != nil {
			writeError(w, mapServiceError(err, "user_not_found"))
			return
		}
	}
	if recipient.BotID != "" {
		writeError(w, "cannot_add_bot")
		return
	}
	reminder, err := h.Messages.AddReminder(r.Context(), principal.WorkspaceID, principal.UserID, targetID, textValue, schedule)
	if err != nil {
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reminder": reminderResponse(reminder)})
}

func reminderIDFields(w http.ResponseWriter, r *http.Request) (map[string]string, domain.ReminderID, bool) {
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return nil, "", false
	}
	id := domain.ReminderID(strings.TrimSpace(fields["reminder"]))
	if id == "" {
		// reminders.complete/delete/info all enumerate not_found.
		writeError(w, "not_found")
		return nil, "", false
	}
	return fields, id, true
}

func (h Handler) completeReminder(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeRemindersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	_, id, ok := reminderIDFields(w, r)
	if !ok {
		return
	}
	if err := h.Messages.CompleteReminder(r.Context(), principal.WorkspaceID, principal.UserID, id); err != nil {
		switch {
		case errors.Is(err, domain.ErrReminderRecurring):
			// reminders.complete refuses a recurring reminder: it has no single
			// occurrence to mark done.
			writeError(w, "cannot_complete_recurring")
		case errors.Is(err, domain.ErrReminderOwnedByOther):
			// A reminder belongs to the member it is for; another member cannot
			// complete it, and Slack says so rather than hiding it as not_found.
			writeError(w, "cannot_complete_others")
		default:
			writeError(w, mapServiceError(err, "not_found"))
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) deleteReminder(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeRemindersWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	_, id, ok := reminderIDFields(w, r)
	if !ok {
		return
	}
	if err := h.Messages.DeleteReminder(r.Context(), principal.WorkspaceID, principal.UserID, id); err != nil {
		writeError(w, mapServiceError(err, "not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) reminderInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeRemindersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	_, id, ok := reminderIDFields(w, r)
	if !ok {
		return
	}
	reminder, err := h.Messages.ReminderInfo(r.Context(), principal.WorkspaceID, principal.UserID, id)
	if err != nil {
		writeError(w, mapServiceError(err, "not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reminder": reminderResponse(reminder)})
}

func (h Handler) listReminders(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeRemindersRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	page, err := h.Messages.Reminders(r.Context(), principal.WorkspaceID, principal.UserID, request)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	result := make([]map[string]any, 0, len(page.Reminders))
	for _, reminder := range page.Reminders {
		result = append(result, reminderResponse(reminder))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reminders": result, "has_more": page.HasMore, "response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}})
}

// The methods Slack serves to user tokens only - the ones that act on a
// person's own snooze, identity, photo, saved items or search - refuse a bot
// token through the one predicate, isBotPrincipal. search.* used to check
// inline and dnd.*, users.identity, users.setPhoto/deletePhoto and stars.* not
// at all, so a bot token could set a member's snooze and photo and read their
// saved items.

// refuseBotToken answers a bot token with user_is_bot, the code the user-only
// methods' pinned enums declare, and reports whether it did.
func refuseBotToken(w http.ResponseWriter, principal auth.Principal) bool {
	if !isBotPrincipal(principal) {
		return false
	}
	writeError(w, "user_is_bot")
	return true
}

// refuseBotSearchToken is refuseBotToken for search.*, which declares no enum;
// Slack answers a bot token there with not_allowed_token_type.
func refuseBotSearchToken(w http.ResponseWriter, principal auth.Principal) bool {
	if !isBotPrincipal(principal) {
		return false
	}
	writeError(w, "not_allowed_token_type")
	return true
}

func (h Handler) searchMessages(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeSearchRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if refuseBotSearchToken(w, principal) {
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	arguments, err := decodeSearchArguments(fields, true)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	page, err := h.searchMessagePage(r.Context(), principal, arguments)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	response, err := h.searchMessageEnvelope(r.Context(), h.origin(r), principal, arguments, page)
	if err != nil {
		writeError(w, "fatal_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "query": arguments.query, "messages": response,
		"has_more": page.HasMore, "response_metadata": map[string]string{"next_cursor": string(page.NextCursor)},
	})
}

func (h Handler) searchFiles(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeSearchRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if refuseBotSearchToken(w, principal) {
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	arguments, err := decodeSearchArguments(fields, false)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	page, err := h.Messages.SearchFiles(r.Context(), principal.WorkspaceID, principal.UserID, domain.FileSearchRequest{
		Query: arguments.query, Count: arguments.count, Page: arguments.page,
		Sort: arguments.sort, Direction: arguments.direction,
	})
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "query": arguments.query, "files": searchFileEnvelope(h.origin(r), arguments, page)})
}

func (h Handler) searchAll(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeSearchRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if refuseBotSearchToken(w, principal) {
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	arguments, err := decodeSearchArguments(fields, false)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	messagePage, err := h.searchMessagePage(r.Context(), principal, arguments)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	messageEnvelope, err := h.searchMessageEnvelope(r.Context(), h.origin(r), principal, arguments, messagePage)
	if err != nil {
		writeError(w, "fatal_error")
		return
	}
	filePage, err := h.Messages.SearchFiles(r.Context(), principal.WorkspaceID, principal.UserID, domain.FileSearchRequest{
		Query: arguments.query, Count: arguments.count, Page: arguments.page,
		Sort: arguments.sort, Direction: arguments.direction,
	})
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "query": arguments.query,
		"messages": messageEnvelope, "files": searchFileEnvelope(h.origin(r), arguments, filePage),
	})
}

type searchArguments struct {
	query       string
	count, page int
	cursor      domain.Cursor
	sort        domain.SearchSort
	direction   domain.SearchDirection
	highlight   bool
}

func decodeSearchArguments(fields map[string]string, allowCursor bool) (searchArguments, error) {
	query := strings.TrimSpace(fields["query"])
	if query == "" {
		return searchArguments{}, decodeFailure("no_query", "query is required")
	}
	count, err := clampLimit(fields["count"], 20, 100)
	if err != nil {
		return searchArguments{}, err
	}
	page, err := pageNumber(fields["page"])
	if err != nil || page > 100 {
		return searchArguments{}, decodeFailure("invalid_arg_name", "page must be between 1 and 100")
	}
	sortOrder, direction, err := domain.NormalizeSearchOrder(fields["sort"], fields["sort_dir"])
	if err != nil {
		return searchArguments{}, decodeFailure("invalid_arg_name", err.Error())
	}
	highlight, err := parseBoolField(fields["highlight"])
	if err != nil {
		return searchArguments{}, decodeFailure("invalid_arg_name", "highlight must be a boolean")
	}
	var cursor domain.Cursor
	rawCursor := strings.TrimSpace(fields["cursor"])
	if rawCursor == "*" {
		rawCursor = ""
	}
	if rawCursor != "" && !allowCursor {
		return searchArguments{}, decodeFailure("invalid_arg_name", "cursor is not supported by this search method")
	}
	if allowCursor {
		cursor, err = decodeMessageCursor(rawCursor, "invalid_arg_name")
		if err != nil {
			return searchArguments{}, err
		}
	}
	return searchArguments{query: query, count: count, page: page, cursor: cursor, sort: sortOrder, direction: direction, highlight: highlight}, nil
}

func (h Handler) searchMessagePage(ctx context.Context, principal auth.Principal, arguments searchArguments) (domain.MessagePage, error) {
	cursor := arguments.cursor
	var page domain.MessagePage
	var err error
	for current := 1; current <= arguments.page; current++ {
		page, err = h.Messages.SearchMessages(ctx, principal.WorkspaceID, principal.UserID, domain.MessageSearchRequest{
			Query: arguments.query, Sort: arguments.sort, Direction: arguments.direction,
			Page: domain.PageRequest{Limit: arguments.count, Cursor: cursor},
		})
		if err != nil || current == arguments.page {
			break
		}
		if !page.HasMore {
			page.Messages = nil
			page.NextCursor = ""
			break
		}
		cursor = page.NextCursor
	}
	return page, err
}

func (h Handler) searchMessageEnvelope(ctx context.Context, origin string, principal auth.Principal, arguments searchArguments, page domain.MessagePage) (map[string]any, error) {
	matches := make([]map[string]any, 0, len(page.Messages))
	var highlightTerms []string
	if arguments.highlight {
		highlightTerms = domain.SearchHighlightTerms(arguments.query)
	}
	// A page of matches usually repeats a handful of channels and authors, so
	// each is resolved once; the permalink needs no call at all, because it is
	// a function of the message and the origin.
	conversations := make(map[domain.ConversationID]domain.Conversation)
	authors := make(map[domain.UserID]domain.User)
	for _, message := range page.Messages {
		match := messageResponse(origin, message)
		if arguments.highlight {
			match["text"] = highlightSearchText(message.Text, highlightTerms)
		}
		conversation, known := conversations[message.Conversation]
		if !known {
			resolved, err := h.Messages.ConversationInfo(ctx, principal.WorkspaceID, principal.UserID, message.Conversation)
			if err != nil {
				return nil, errors.New("search result hydration failed")
			}
			conversation, conversations[message.Conversation] = resolved, resolved
		}
		author, known := authors[message.AuthorID]
		if !known {
			resolved, err := h.Messages.UserInfo(ctx, principal.WorkspaceID, principal.UserID, message.AuthorID)
			if err != nil {
				return nil, errors.New("search result hydration failed")
			}
			author, authors[message.AuthorID] = resolved, resolved
		}
		match["channel"] = conversationResponse(conversation)
		match["team"] = principal.WorkspaceID
		match["username"] = author.Name
		match["permalink"] = messagePermalink(origin, message)
		matches = append(matches, match)
	}
	pageCount := 0
	if page.Total > 0 {
		pageCount = (page.Total + arguments.count - 1) / arguments.count
	}
	first, last := 0, 0
	if len(matches) > 0 {
		first = (arguments.page-1)*arguments.count + 1
		last = first + len(matches) - 1
	}
	pagination := map[string]any{"first": first, "last": last, "page": arguments.page, "per_page": arguments.count, "page_count": pageCount, "total_count": page.Total}
	paging := map[string]any{"count": arguments.count, "page": arguments.page, "pages": pageCount, "total": page.Total}
	return map[string]any{"matches": matches, "total": page.Total, "pagination": pagination, "paging": paging}, nil
}

// Slack's highlight markers: search with highlight=true wraps each matched
// term in U+E000 and U+E001, private-use characters no message text carries.
const (
	searchHighlightStart = "\ue000"
	searchHighlightEnd   = "\ue001"
)

// highlightSearchText wraps every case-insensitive occurrence of each term in
// Slack's highlight markers. Overlapping matches merge into one span. Text
// whose lower-casing changes its byte length is left unmarked rather than
// marked at the wrong offsets.
func highlightSearchText(text string, terms []string) string {
	lower := strings.ToLower(text)
	if len(lower) != len(text) || len(terms) == 0 {
		return text
	}
	marked := make([]bool, len(text))
	for _, term := range terms {
		term = strings.ToLower(term)
		if term == "" || len(term) > len(lower) {
			continue
		}
		for offset := 0; ; {
			index := strings.Index(lower[offset:], term)
			if index < 0 {
				break
			}
			for position := offset + index; position < offset+index+len(term); position++ {
				marked[position] = true
			}
			offset += index + len(term)
		}
	}
	var result strings.Builder
	inside := false
	for position := 0; position < len(text); position++ {
		if marked[position] && !inside {
			result.WriteString(searchHighlightStart)
			inside = true
		} else if !marked[position] && inside {
			result.WriteString(searchHighlightEnd)
			inside = false
		}
		result.WriteByte(text[position])
	}
	if inside {
		result.WriteString(searchHighlightEnd)
	}
	return result.String()
}

func searchFileEnvelope(origin string, arguments searchArguments, page domain.FilePage) map[string]any {
	matches := make([]map[string]any, 0, len(page.Files))
	for _, file := range page.Files {
		matches = append(matches, slackobject.File(origin, file))
	}
	pageCount := 0
	if page.Total > 0 {
		pageCount = (page.Total + arguments.count - 1) / arguments.count
	}
	first, last := 0, 0
	if len(matches) > 0 {
		first = (arguments.page-1)*arguments.count + 1
		last = first + len(matches) - 1
	}
	return map[string]any{
		"matches": matches, "total": page.Total,
		"pagination": map[string]any{"first": first, "last": last, "page": arguments.page, "per_page": arguments.count, "page_count": pageCount, "total_count": page.Total},
		"paging":     map[string]any{"count": arguments.count, "page": arguments.page, "pages": pageCount, "total": page.Total},
	}
}

func (h Handler) remoteFileAdd(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeRemoteFilesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["external_id"]) == "" || strings.TrimSpace(fields["title"]) == "" || strings.TrimSpace(fields["external_url"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.AddRemoteFile(r.Context(), principal.WorkspaceID, principal.UserID, domain.RemoteFile{ExternalID: fields["external_id"], Title: fields["title"], FileType: fields["filetype"], ExternalURL: fields["external_url"], PreviewImage: fields["preview_image"], IndexableContents: fields["indexable_file_contents"]})
	if err != nil {
		reason := mapServiceError(err, "remote_file_not_found")
		if errors.Is(err, store.ErrAlreadyExists) {
			reason = "remote_file_already_exists"
		}
		writeError(w, reason)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "file": remoteFileResponse(value)})
}

func (h Handler) remoteFileInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeRemoteFilesRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	lookup, lookupErr := remoteFileLookup(fields)
	if lookupErr != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.RemoteFileInfo(r.Context(), principal.WorkspaceID, principal.UserID, lookup)
	if err != nil {
		writeError(w, mapServiceError(err, "remote_file_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "file": remoteFileResponse(value)})
}

func (h Handler) remoteFilesList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeRemoteFilesRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// channel, ts_from and ts_to are declared by the pinned operation and sent
	// by every official SDK. They used to be ignored, so a filtered request
	// was answered with every remote file in the workspace.
	filter := domain.RemoteFileFilter{Channel: domain.ConversationID(strings.TrimSpace(fields["channel"]))}
	for _, bound := range []struct {
		name string
		into *time.Time
	}{{"ts_from", &filter.From}, {"ts_to", &filter.To}} {
		micros, present, boundErr := optionalEpoch(fields[bound.name])
		if boundErr != nil {
			writeDecodeError(w, boundErr)
			return
		}
		if present {
			*bound.into = time.UnixMicro(micros).UTC()
		}
	}
	page, err := h.Messages.RemoteFiles(r.Context(), principal.WorkspaceID, principal.UserID, filter, request)
	if err != nil {
		writeError(w, mapServiceError(err, "remote_files_unavailable"))
		return
	}
	files := make([]map[string]any, 0, len(page.Files))
	for _, value := range page.Files {
		files = append(files, remoteFileResponse(value))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "files": files, "response_metadata": map[string]any{"next_cursor": page.NextCursor}, "has_more": page.HasMore})
}

func (h Handler) remoteFileRemove(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeRemoteFilesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	lookup, lookupErr := remoteFileLookup(fields)
	if lookupErr != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.RemoveRemoteFile(r.Context(), principal.WorkspaceID, principal.UserID, lookup); err != nil {
		writeError(w, mapServiceError(err, "remote_file_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) remoteFileShare(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeRemoteFilesShare)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	lookup, lookupErr := remoteFileLookup(fields)
	channels := parseIDList[domain.ConversationID](fields["channels"])
	if lookupErr != nil || len(channels) == 0 {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.ShareRemoteFile(r.Context(), principal.WorkspaceID, principal.UserID, lookup, channels)
	if err != nil {
		writeError(w, mapServiceError(err, "remote_file_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "file": remoteFileResponse(value)})
}

func (h Handler) remoteFileUpdate(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeRemoteFilesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	lookup, lookupErr := remoteFileLookup(fields)
	if lookupErr != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	update := domain.RemoteFileUpdate{Lookup: lookup}
	if value, ok := fields["title"]; ok {
		update.SetTitle, update.Title = true, value
	}
	if value, ok := fields["filetype"]; ok {
		update.SetFileType, update.FileType = true, value
	}
	if value, ok := fields["external_url"]; ok {
		update.SetExternalURL, update.ExternalURL = true, value
	}
	if value, ok := fields["preview_image"]; ok {
		update.SetPreviewImage, update.PreviewImage = true, value
	}
	if value, ok := fields["indexable_file_contents"]; ok {
		update.SetIndexableData, update.IndexableContents = true, value
	}
	value, err := h.Messages.UpdateRemoteFile(r.Context(), principal.WorkspaceID, principal.UserID, update)
	if err != nil {
		writeError(w, mapServiceError(err, "remote_file_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "file": remoteFileResponse(value)})
}

func remoteFileLookup(fields map[string]string) (domain.RemoteFileLookup, error) {
	lookup := domain.RemoteFileLookup{ID: domain.FileID(strings.TrimSpace(fields["file"])), ExternalID: strings.TrimSpace(fields["external_id"])}
	if !lookup.Valid() {
		return domain.RemoteFileLookup{}, errors.New("exactly one remote file identifier is required")
	}
	return lookup, nil
}

func remoteFileResponse(value domain.RemoteFile) map[string]any {
	channels := make([]string, 0, len(value.SharedChannels))
	for _, channel := range value.SharedChannels {
		channels = append(channels, string(channel))
	}
	return map[string]any{"id": value.ID, "external_id": value.ExternalID, "title": value.Title, "filetype": value.FileType, "external_url": value.ExternalURL, "preview_image": value.PreviewImage, "indexable_file_contents": value.IndexableContents, "created": value.CreatedAt.Unix(), "deleted": value.Deleted, "channels": channels}
}

func (h Handler) fileInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeFilesRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	fileID := domain.FileID(strings.TrimSpace(fields["file"]))
	if fileID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	file, err := h.Messages.FileInfo(r.Context(), principal.WorkspaceID, principal.UserID, fileID)
	if err != nil {
		writeError(w, mapServiceError(err, "file_not_found"))
		return
	}
	response := slackobject.File(h.origin(r), file)
	h.addSnippetFields(r.Context(), principal, response, file)
	// The pinned 200 schema requires comments. Slack retired file comments
	// and no route here creates one, so the page is always empty and final.
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "file": response, "comments": []any{}, "response_metadata": map[string]any{"next_cursor": ""}})
}

func (h Handler) deleteFile(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeFilesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	fileID := domain.FileID(strings.TrimSpace(fields["file"]))
	if fileID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.DeleteFile(r.Context(), principal.WorkspaceID, principal.UserID, fileID); err != nil {
		writeError(w, mapServiceError(err, "file_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) deleteFileComment(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeFilesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	fileID := domain.FileID(strings.TrimSpace(fields["file"]))
	commentID := domain.FileCommentID(strings.TrimSpace(fields["id"]))
	if fileID == "" || commentID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.DeleteFileComment(r.Context(), principal.WorkspaceID, principal.UserID, fileID, commentID); err != nil {
		writeError(w, mapServiceError(err, "comment_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) shareFilePublic(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeFilesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	fileID := domain.FileID(strings.TrimSpace(fields["file"]))
	if fileID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	file, err := h.Messages.ShareFilePublic(r.Context(), principal.WorkspaceID, principal.UserID, fileID)
	if err != nil {
		writeError(w, mapServiceError(err, "file_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "file": slackobject.File(h.origin(r), file), "permalink_public": slackobject.FileURLs{Origin: h.origin(r)}.Public(file.PublicToken)})
}

func (h Handler) revokeFilePublic(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeFilesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	fileID := domain.FileID(strings.TrimSpace(fields["file"]))
	if fileID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	file, err := h.Messages.RevokeFilePublic(r.Context(), principal.WorkspaceID, principal.UserID, fileID)
	if err != nil {
		writeError(w, mapServiceError(err, "file_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "file": slackobject.File(h.origin(r), file)})
}

func (h Handler) filesList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeFilesRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// files.list declares user, channel, ts_from, ts_to, types, count, page and
	// show_files_hidden_by_limit. None of them was implemented: the only decode
	// was limit/cursor, so `?channel=C1` returned every file the principal could
	// see across every channel with `"ok":true`.
	//
	// Answering a scoped request with unscoped data is the defect, but refusing a
	// documented parameter is not the remedy — `count` is how the official SDK
	// paginates this method, and rejecting it broke that suite. Every declared
	// parameter is honoured here instead.
	filter, err := decodeFileFilter(fields)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// /files.list declares user_not_found. A filter naming a user this workspace
	// does not have is a wrong request, and answering it with an empty list told
	// the caller the user simply owns no files.
	if filter.user != "" {
		if _, infoErr := h.Messages.UserInfo(r.Context(), principal.WorkspaceID, principal.UserID, domain.UserID(filter.user)); infoErr != nil {
			writeError(w, mapServiceError(infoErr, "user_not_found"))
			return
		}
	}
	window, err := h.scanFiles(r.Context(), principal, filter)
	if err != nil {
		var bound decodeError
		if errors.As(err, &bound) {
			writeError(w, bound.code)
			return
		}
		// /files.list declares user_not_found and no file-not-found code: the only
		// referent this read can fail to find is the principal's own workspace
		// membership.
		writeError(w, mapServiceError(err, "user_not_found"))
		return
	}
	files := make([]map[string]any, 0, len(window.files))
	for _, file := range window.files {
		files = append(files, slackobject.File(h.origin(r), file))
	}
	pages := (window.total + filter.count - 1) / filter.count
	if pages == 0 {
		pages = 1
	}
	// The pinned 200 schema is additionalProperties:false over exactly
	// {ok, files, paging}. `has_more` and `response_metadata` used to be emitted
	// here; neither is declared, and `has_more:true` next to a hard-coded empty
	// `next_cursor` described a page no caller could ever reach. `paging.count`
	// is the requested page size, as the operation's own pinned example shows
	// (`count: 100` beside two returned files).
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "files": files, "paging": map[string]any{"count": filter.count, "page": filter.page, "pages": pages, "total": window.total}})
}

// fileFilterWindow is the complete answer to one filtered files.list: the
// requested page and the true size of the filtered collection.
type fileFilterWindow struct {
	files []domain.File
	total int
}

// errFileScanIncomplete reports that the scan behind a filtered files.list did
// not reach the end of the collection, so no complete answer exists to send.
// /files.list declares request_timeout and no other code that can describe an
// unfinished read.
var errFileScanIncomplete = decodeFailure("request_timeout", "files.list could not read the whole collection in time")

// scanFiles reads the workspace's files in pages and applies the filter above
// the repository, which has no filtered read of its own.
//
// It keeps only the requested page plus a running count, so memory is
// proportional to `count` rather than to the workspace, and `paging.total`
// describes the whole filtered collection instead of whichever prefix was
// scanned.
//
// The scan used to stop after 20,000 stored rows and answer request_timeout.
// Because the total describes the whole collection the scan always started at
// row one, so past that size every call failed, permanently, for everyone — and
// any principal with files:write could get there by uploading one-byte files. A
// ceiling a user can reach is not a budget.
//
// What is bounded now is what one call may spend, not what it may describe:
// fileScanBudget bounds wall-clock time on top of the caller's deadline, so
// reaching it means the read genuinely did not finish; a repository handing back
// a cursor it has already given is stopped rather than followed forever; and
// only `count` files are retained.
//
// This is the most a transport can do above a repository that cannot narrow the
// read. The repair is a filtered, counted read in the store, recorded as the
// follow-up this method waits on.
func (h Handler) scanFiles(ctx context.Context, principal auth.Principal, filter fileFilter) (fileFilterWindow, error) {
	first := (filter.page - 1) * filter.count
	last := first + filter.count
	window := fileFilterWindow{files: make([]domain.File, 0, filter.count)}
	scan := domain.PageRequest{Limit: fileFilterScanPage}
	ctx, cancel := context.WithTimeout(ctx, fileScanBudget)
	defer cancel()
	seen := make(map[domain.Cursor]struct{})
	for {
		if ctx.Err() != nil {
			return fileFilterWindow{}, errFileScanIncomplete
		}
		page, err := h.Messages.Files(ctx, principal.WorkspaceID, principal.UserID, scan)
		if err != nil {
			if ctx.Err() != nil {
				return fileFilterWindow{}, errFileScanIncomplete
			}
			return fileFilterWindow{}, err
		}
		for _, file := range page.Files {
			if !filter.matches(file) {
				continue
			}
			if window.total >= first && window.total < last {
				window.files = append(window.files, file)
			}
			window.total++
		}
		if !page.HasMore {
			return window, nil
		}
		if _, repeated := seen[page.NextCursor]; page.NextCursor == "" || repeated {
			// The repository claims another page and points at a place it has
			// already served. Following it is an infinite loop, and calling it a
			// complete read would report the collection as smaller than it is.
			return fileFilterWindow{}, errFileScanIncomplete
		}
		seen[page.NextCursor] = struct{}{}
		scan.Cursor = page.NextCursor
	}
}

// fileFilterScanPage is how much of the collection one repository read returns,
// and fileScanBudget is how long the whole traversal behind one files.list may
// take. Neither is a ceiling on what the answer may describe: the budget bounds
// the work a single request can cost this process, which nothing else does —
// cmd/server deliberately sets no WriteTimeout, and Go does not cancel a request
// context on one, so a caller that has hung up cannot be relied on to end the
// read.
const (
	fileFilterScanPage = 200
	fileScanBudget     = 15 * time.Second
)

// fileFilter carries every parameter /files.list declares.
type fileFilter struct {
	user    string
	channel string
	// tsFrom and tsTo are whole microseconds since the epoch. The pinned
	// parameters are `type: number` and both bounds are documented inclusive, so
	// truncating the fraction dropped a file at 100.5 from `ts_to=100.9`.
	tsFrom  int64
	hasFrom bool
	tsTo    int64
	hasTo   bool
	types   []string
	count   int
	page    int
}

func decodeFileFilter(fields map[string]string) (fileFilter, error) {
	filter := fileFilter{user: strings.TrimSpace(fields["user"]), channel: strings.TrimSpace(fields["channel"])}
	var err error
	if filter.count, err = clampLimit(fields["count"], 100, 1000); err != nil {
		return fileFilter{}, err
	}
	if filter.page, err = pageNumber(fields["page"]); err != nil {
		return fileFilter{}, err
	}
	if filter.tsFrom, filter.hasFrom, err = optionalEpoch(fields["ts_from"]); err != nil {
		return fileFilter{}, err
	}
	if filter.tsTo, filter.hasTo, err = optionalEpoch(fields["ts_to"]); err != nil {
		return fileFilter{}, err
	}
	// show_files_hidden_by_limit selects truncated placeholders for files this
	// deployment never hides, so the answer is the same either way — but it is a
	// declared boolean, and accepting `show_files_hidden_by_limit=perhaps`
	// silently would hide a caller's mistake.
	if _, err := parseBoolFields(fields, "show_files_hidden_by_limit"); err != nil {
		return fileFilter{}, decodeFailure("invalid_arg_name", "show_files_hidden_by_limit must be a boolean")
	}
	// unknown_type appears in exactly one enum in the whole pinned snapshot, and
	// it is this operation's. Matching nothing for an unrecognised name answered
	// ok:true with an empty list, which is the answer for "no such file" and not
	// for "no such type" — and `types=images,bogus` hid the mistake entirely.
	for _, value := range strings.Split(fields["types"], ",") {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		if !slackFileTypeIsDeclared(value) {
			return fileFilter{}, decodeFailure("unknown_type", value+" is not a file type")
		}
		filter.types = append(filter.types, value)
	}
	return filter, nil
}

// optionalEpoch reads a `type: number` epoch-seconds bound as whole microseconds.
// It shares domain.ParseTimestampBound, the reader every timestamp bound in
// this transport uses, so a negative or overflowing value is refused here
// exactly as it is on every other bound.
func optionalEpoch(raw string) (int64, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false, nil
	}
	// A bare fraction is a legal JSON number for these parameters, but never a
	// legal Slack `ts`, so it is normalised here rather than in the shared reader.
	if strings.HasPrefix(raw, ".") {
		raw = "0" + raw
	}
	bound, err := domain.ParseTimestampBound(raw)
	if err != nil {
		return 0, false, decodeFailure("invalid_arg_name", "timestamp filters are non-negative epoch seconds")
	}
	return bound.UnixMicro(), true, nil
}

func (f fileFilter) matches(file domain.File) bool {
	if f.user != "" && string(file.Uploader) != f.user {
		return false
	}
	if f.channel != "" {
		shared := false
		for _, conversation := range file.SharedChannels {
			if string(conversation) == f.channel {
				shared = true
				break
			}
		}
		if !shared {
			return false
		}
	}
	// Both bounds are declared inclusive.
	created := file.CreatedAt.UnixMicro()
	if f.hasFrom && created < f.tsFrom {
		return false
	}
	if f.hasTo && created > f.tsTo {
		return false
	}
	if len(f.types) > 0 && !slackFileTypeMatches(f.types, file) {
		return false
	}
	return true
}

// slackFileTypeIsDeclared reports whether a `types` name is one the pinned
// operation names. It is the closed set the description enumerates
// ("types=spaces,snippets", default "all"); anything else is unknown_type.
func slackFileTypeIsDeclared(value string) bool {
	switch value {
	case "all", "spaces", "snippets", "images", "gdocs", "zips", "pdfs":
		return true
	default:
		return false
	}
}

// slackFileTypeMatches maps the file-type filter onto the stored media type.
// "all" matches everything; the remaining names follow the published grouping.
// Every name reaching it is one slackFileTypeIsDeclared accepted.
func slackFileTypeMatches(types []string, file domain.File) bool {
	mime := strings.ToLower(file.MIMEType)
	for _, value := range types {
		switch value {
		case "all":
			return true
		case "images":
			if strings.HasPrefix(mime, "image/") {
				return true
			}
		case "videos":
			if strings.HasPrefix(mime, "video/") {
				return true
			}
		case "pdfs":
			if mime == "application/pdf" {
				return true
			}
		case "zips":
			// An archive is an ordinary upload this system stores, so `zips` used
			// to answer an empty list for a workspace full of them.
			if mime == "application/zip" || mime == "application/x-zip-compressed" {
				return true
			}
		case "snippets":
			// A snippet is the inline text a member typed, told apart from an
			// ordinary text upload by its syntax file type. It used to match every
			// text/* upload, which returned ordinary .txt and .csv files for a
			// filter that asks for something else entirely.
			if file.IsSnippet() {
				return true
			}
		case "spaces", "gdocs":
			// Slack Posts and Google Docs are authored inside Slack, not uploaded,
			// and this system produces none of them.
		}
	}
	return false
}

const maxUploadBytes = 100 << 20

// maxUploadFieldBytes, maxUploadFields and maxUploadRequestBytes bound an upload
// request as a whole.
//
// Only the per-field ceiling used to exist, and a per-part ceiling bounds nothing
// while the number of parts is unbounded: a multipart body of repeated one-mebibyte
// fields was read into the `fields` map without limit, and neither the multipart
// reader nor `r.Body` was capped, so a 136 MiB request allocated several hundred
// mebibytes of heap. Both upload routes accept a token in the body, so that whole
// cost was payable before any credential had been checked.
const (
	maxUploadFieldBytes = 1 << 20
	maxUploadFields     = 32
	// The file itself may reach maxUploadBytes; the remainder covers the declared
	// fields at their own ceiling plus multipart framing.
	maxUploadRequestBytes = maxUploadBytes + (maxUploadFields+1)*maxUploadFieldBytes
)

func (h Handler) fileUpload(w http.ResponseWriter, r *http.Request) {
	r = promoteQueryToken(r)
	deferAuth := bodyOnlyToken(r)
	var principal auth.Principal
	var err error
	if !deferAuth {
		if principal, err = h.authenticate(r, auth.ScopeFilesWrite); err != nil {
			writeAuthError(w, err)
			return
		}
	}
	spool, fields, filename, mimeType, err := spoolUpload(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// The spool file is removed on every exit from here on. It used to be
	// registered only after the deferred authentication below, so an unauthenticated
	// caller left a file of up to maxUploadBytes on disk on every attempt and
	// nothing ever reclaimed it.
	defer spool.release()
	if deferAuth {
		if principal, err = h.authenticate(withBearerToken(r, fields["token"]), auth.ScopeFilesWrite); err != nil {
			writeAuthError(w, err)
			return
		}
	}
	// A spool-file failure is a server-side failure. `upload_failed` is in no pinned
	// enum; /users.setPhoto declares `fatal_error` and /files.upload declares no
	// server-side code at all, so the pinned spec does not settle files.upload and
	// `fatal_error` is used for both to keep the two siblings consistent.
	source := spool.file
	stat, err := source.Stat()
	if err != nil {
		writeError(w, "fatal_error")
		return
	}
	title := strings.TrimSpace(fields["title"])
	if title == "" {
		title = filename
	}
	// A content= upload is an inline snippet the member typed, not a file they
	// picked, so it carries a syntax file type — the filetype argument, or "text"
	// when none is given. A multipart file upload carries none and stays hosted.
	fileType := ""
	if strings.TrimSpace(fields["content"]) != "" {
		if fileType = strings.TrimSpace(fields["filetype"]); fileType == "" {
			fileType = "text"
		}
	}
	file, err := h.Messages.UploadFile(r.Context(), principal.WorkspaceID, principal.UserID, filename, title, mimeType, fileType, stat.Size(), source)
	if err != nil {
		writeError(w, mapServiceError(err, "file_not_found"))
		return
	}
	// files.upload shares the hosted file into any channels the caller named,
	// posting initial_comment as each share message and threading it under
	// thread_ts. Every destination is validated before any share, so a bad
	// channel refuses the whole request rather than leaving the file half-shared.
	if channels := parseIDList[domain.ConversationID](fields["channels"]); len(channels) > 0 {
		shared, shareErr := h.Messages.ShareUploadedFile(r.Context(), principal.WorkspaceID, principal.UserID, file.ID, channels, fields["initial_comment"], domain.MessageTimestamp(strings.TrimSpace(fields["thread_ts"])))
		if shareErr != nil {
			if errors.Is(shareErr, domain.ErrConversationAlreadyArchived) {
				// As in files.completeUploadExternal: the current reference does not
				// enumerate is_archived, and names a channel that cannot accept the
				// share message posting_to_channel_denied.
				writeError(w, "posting_to_channel_denied")
				return
			}
			writeError(w, mapServiceError(shareErr, "invalid_channel"))
			return
		}
		file.SharedChannels = shared
	}
	response := slackobject.File(h.origin(r), file)
	h.addSnippetFields(r.Context(), principal, response, file)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "file": response})
}

func (h Handler) downloadFile(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeFilesRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fileID := domain.FileID(strings.TrimSpace(r.PathValue("file")))
	if fileID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	file, source, err := h.Messages.OpenFile(r.Context(), principal.WorkspaceID, principal.UserID, fileID)
	if err != nil {
		writeError(w, mapServiceError(err, "file_not_found"))
		return
	}
	defer source.Close()
	w.Header().Set("Content-Length", strconv.FormatInt(file.Size, 10))
	blobHeaders(w, file.MIMEType, file.Name)
	_, _ = io.Copy(w, source)
}

// thumbSourceLimit bounds how large an image the server decodes to build a
// thumb_N, so one request cannot pull an enormous file into memory; a larger
// image is served at full size, as is one that cannot be downscaled.
const thumbSourceLimit = 25 << 20

// downloadFileThumb serves thumb_N, the image downscaled so neither side
// exceeds N, to a token that may read the file, as url_private serves the
// original. An image already within N is re-encoded at its own size; a file
// that is not an image this can downscale is served as it is.
func (h Handler) downloadFileThumb(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeFilesRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fileID := domain.FileID(strings.TrimSpace(r.PathValue("file")))
	size, err := strconv.Atoi(r.PathValue("size"))
	if fileID == "" || err != nil || !slices.Contains(slackobject.ThumbSizes, size) {
		writeError(w, "invalid_arg_name")
		return
	}
	file, source, err := h.Messages.OpenFile(r.Context(), principal.WorkspaceID, principal.UserID, fileID)
	if err != nil {
		writeError(w, mapServiceError(err, "file_not_found"))
		return
	}
	defer source.Close()
	if !thumbnail.Supported(file.MIMEType) || file.Size > thumbSourceLimit {
		w.Header().Set("Content-Length", strconv.FormatInt(file.Size, 10))
		blobHeaders(w, file.MIMEType, file.Name)
		_, _ = io.Copy(w, source)
		return
	}
	data, err := io.ReadAll(io.LimitReader(source, thumbSourceLimit+1))
	if err != nil {
		writeError(w, mapServiceError(err, "file_not_found"))
		return
	}
	preview, previewType, err := thumbnail.Generate(data, size)
	if err != nil {
		// Bytes that do not decode as the image their type claims are served
		// as they are rather than as a broken thumbnail.
		preview, previewType = data, file.MIMEType
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(preview)))
	blobHeaders(w, previewType, file.Name)
	_, _ = w.Write(preview)
}

// capabilityHeaders protect a download whose URL is itself the credential.
//
// Both public download routes carry an unguessable token in the path, so the URL
// is a bearer capability: anything that retains it can replay the download. They
// answered with neither header, so a shared or intermediary cache was free to
// store the body under that URL, and any HTML the file is embedded in leaked the
// whole capability onward in the Referer of every outbound link.
func capabilityHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

// renderableBlobTypes is the closed set of content types this transport is
// willing to name for bytes it did not produce. Every member is a raster image
// format that a browser paints as an image and can never interpret as a
// document, so naming one cannot make an upload run as script on this origin.
// image/svg+xml is deliberately absent: an SVG is an XML document that carries
// <script> and executes when it is rendered at a top-level URL.
var renderableBlobTypes = map[string]struct{}{
	"image/png":  {},
	"image/jpeg": {},
	"image/gif":  {},
	"image/webp": {},
	"image/bmp":  {},
}

// blobHeaders is the header contract of every response in this transport that
// carries bytes out of storage.
//
// Every byte it serves is attacker-supplied: /files.upload and /users.setPhoto
// take both the bytes and their declared type from the request, and nothing below
// this transport verifies that the two agree. Serving the declared type — or, on
// the photo route, the type http.DetectContentType read back out of those same
// bytes — meant that a member could upload an HTML document labelled image/png
// and have the public, unauthenticated capability URL answer
// `200 text/html`. The document then ran on the application's own origin, read
// the CSRF token out of /app and satisfied both halves of the cross-site defence
// honestly: full session takeover, reachable by any member.
//
// So the type is not taken from the request and is not sniffed. It is chosen
// here, from renderableBlobTypes, and everything else is application/octet-stream:
//
//   - Content-Type is a type this system chose, never one it read;
//   - X-Content-Type-Options stops a browser from sniffing its way back to a
//     document type;
//   - Content-Disposition: attachment guarantees a non-image is never rendered at
//     all, and an allow-listed image is served inline so avatars and previews
//     still display;
//   - Content-Security-Policy leaves a rendered document with no capability
//     whatsoever, so the defence still holds if a future browser disregards the
//     three headers above.
//
// This stands alone: it is correct even when the stored bytes are hostile.
// Refusing hostile bytes at the door belongs to the upload path — see the
// follow-up recorded on service.SetUserPhoto — and neither fix substitutes for
// the other.
func blobHeaders(w http.ResponseWriter, declared, filename string) {
	contentType := "application/octet-stream"
	disposition := "attachment"
	if mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(declared)); err == nil {
		if _, ok := renderableBlobTypes[strings.ToLower(mediaType)]; ok {
			contentType, disposition = strings.ToLower(mediaType), "inline"
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	if strings.TrimSpace(filename) == "" {
		filename = "download"
	}
	w.Header().Set("Content-Disposition", disposition+"; filename="+strconv.Quote(filepath.Base(filename)))
}

func (h Handler) downloadPublicFile(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.PathValue("token"))
	if token == "" {
		http.NotFound(w, r)
		return
	}
	file, source, err := h.Messages.OpenPublicFile(r.Context(), token)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer source.Close()
	capabilityHeaders(w)
	w.Header().Set("Content-Length", strconv.FormatInt(file.Size, 10))
	blobHeaders(w, file.MIMEType, file.Name)
	if _, err := io.Copy(w, source); err != nil {
		return
	}
}

func (h Handler) downloadUserPhoto(w http.ResponseWriter, r *http.Request) {
	workspaceID := domain.WorkspaceID(strings.TrimSpace(r.PathValue("workspace")))
	userID := domain.UserID(strings.TrimSpace(r.PathValue("user")))
	token := strings.TrimSpace(r.PathValue("token"))
	if workspaceID == "" || userID == "" || token == "" {
		http.NotFound(w, r)
		return
	}
	_, source, err := h.Messages.OpenUserPhoto(r.Context(), workspaceID, userID, token)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer source.Close()
	// This always answered application/octet-stream, so a browser downloaded an
	// avatar as a binary blob instead of rendering it. It then answered
	// http.DetectContentType of the stored bytes, which is how an HTML document
	// uploaded as image/png came back as text/html on a public URL. The sniffed
	// value is now a candidate, never the answer: blobHeaders serves it only if it
	// is one of the image types this transport chose to name, and makes the
	// response inert either way. domain.User carries no MIME type and
	// OpenUserPhoto does not return the blob's, so the candidate has to be read
	// from the leading bytes; see the follow-up recorded for OpenUserPhoto.
	prefix := make([]byte, 512)
	read, readErr := io.ReadFull(source, prefix)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		http.NotFound(w, r)
		return
	}
	prefix = prefix[:read]
	capabilityHeaders(w)
	blobHeaders(w, http.DetectContentType(prefix), "photo")
	if _, err := w.Write(prefix); err != nil {
		return
	}
	_, _ = io.Copy(w, source)
}

// downloadEmojiImage serves an uploaded custom emoji's image. Like Slack's
// emoji URLs it needs no credentials, so the clients that render a message's
// custom emoji can fetch it the way they fetch any image.
func (h Handler) downloadEmojiImage(w http.ResponseWriter, r *http.Request) {
	workspaceID := domain.WorkspaceID(strings.TrimSpace(r.PathValue("workspace")))
	token := strings.TrimSpace(r.PathValue("token"))
	if workspaceID == "" || token == "" {
		http.NotFound(w, r)
		return
	}
	mimeType, image, err := h.Messages.OpenEmojiImage(r.Context(), workspaceID, token)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	capabilityHeaders(w)
	w.Header().Set("Content-Length", strconv.Itoa(len(image)))
	blobHeaders(w, mimeType, "emoji")
	_, _ = w.Write(image)
}

// bodyOnlyToken reports that the only place this request can carry its token is
// the multipart body. auth.Stored.Authenticate falls back to r.FormValue, which
// calls ParseMultipartForm and consumes the stream; r.MultipartReader() then fails
// with "http: multipart handled by ParseMultipartForm" and the uploaded bytes are
// gone. The pinned /files.upload and /users.setPhoto both declare `token` as a
// formData parameter, so this placement has to work: the upload is spooled first
// and the token taken from the decoded fields.
//
// Reading the body before authenticating is unavoidable for this placement; the
// spool is bounded by maxUploadBytes, which is the same bound an authenticated
// upload already has.
func bodyOnlyToken(r *http.Request) bool {
	if headerToken(r) != "" {
		return false
	}
	return strings.ToLower(strings.TrimSpace(strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0])) == "multipart/form-data"
}

// promoteQueryToken moves a URL-query token into the Authorization header so the
// authenticator never reaches r.FormValue, which would consume a multipart body.
//
// It runs before the body is read, so the copy keeps the body. It used to share
// withBearerToken, which empties it: `POST /api/files.upload?token=…` carrying a
// multipart file was answered `invalid_form_data`, because the upload had been
// discarded before the multipart reader ever saw it.
func promoteQueryToken(r *http.Request) *http.Request {
	if headerToken(r) != "" {
		return r
	}
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		return r
	}
	clone := r.Clone(r.Context())
	clone.Header.Set("Authorization", "Bearer "+token)
	return clone
}

// headerToken is the bearer credential the Authorization header carries, read
// with the one case-insensitive parser every surface shares.
func headerToken(r *http.Request) string {
	token, _ := bearer.Token(r.Header.Get("Authorization"))
	return token
}

// withBearerToken returns r, or a shallow copy carrying token as a bearer header.
// The copy's body is emptied because its only caller is the deferred
// authentication that runs after the body has already been spooled.
func withBearerToken(r *http.Request, token string) *http.Request {
	token = strings.TrimSpace(token)
	if token == "" || headerToken(r) != "" {
		return r
	}
	clone := r.Clone(r.Context())
	clone.Body = http.NoBody
	clone.Header.Set("Authorization", "Bearer "+token)
	return clone
}

// uploadSpool owns the temporary file behind one upload. release removes it, and
// both callers register the release on the statement immediately after
// spoolUpload returns, before any other exit can be taken.
type uploadSpool struct{ file *os.File }

func (s uploadSpool) release() {
	if s.file == nil {
		return
	}
	_ = s.file.Close()
	_ = os.Remove(s.file.Name())
}

func spoolUpload(w http.ResponseWriter, r *http.Request) (uploadSpool, map[string]string, string, string, error) {
	// The request is bounded as a whole before a byte of it is read. Both routes
	// accept the token in the body, so everything below runs for an anonymous
	// caller, and the per-part ceilings alone bounded neither the heap nor the
	// bytes read.
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadRequestBytes)
	temporary, err := os.CreateTemp("", "sameoldchat-upload-*")
	if err != nil {
		return uploadSpool{}, nil, "", "", err
	}
	spool := uploadSpool{file: temporary}
	cleanup := func(uploadErr error) (uploadSpool, map[string]string, string, string, error) {
		spool.release()
		return uploadSpool{}, nil, "", "", uploadErr
	}
	fields := make(map[string]string)
	filename := ""
	mimeType := ""
	seen := make(map[string]struct{})
	contentType := strings.ToLower(strings.TrimSpace(strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0]))
	if contentType == "multipart/form-data" {
		reader, err := r.MultipartReader()
		if err != nil {
			return cleanup(err)
		}
		for {
			part, nextErr := reader.NextPart()
			if errors.Is(nextErr, io.EOF) {
				break
			}
			if nextErr != nil {
				return cleanup(nextErr)
			}
			name := part.FormName()
			if name == "" {
				part.Close()
				return cleanup(errors.New("multipart field name is required"))
			}
			if _, exists := seen[name]; exists {
				part.Close()
				return cleanup(errors.New("duplicate multipart field"))
			}
			if len(seen) >= maxUploadFields {
				part.Close()
				return cleanup(decodeFailure("invalid_form_data", "upload declares too many fields"))
			}
			seen[name] = struct{}{}
			if name == "file" || name == "image" {
				if part.FileName() == "" {
					part.Close()
					return cleanup(errors.New("file filename is required"))
				}
				filename = filepath.Base(part.FileName())
				mimeType = strings.TrimSpace(part.Header.Get("Content-Type"))
				if mimeType == "application/octet-stream" {
					mimeType = ""
				}
				if err := copyUploadPart(temporary, part); err != nil {
					part.Close()
					return cleanup(err)
				}
				part.Close()
				continue
			}
			value, err := readUploadField(part)
			part.Close()
			if err != nil {
				return cleanup(err)
			}
			fields[name] = value
		}
	} else {
		decoded, err := decodeFields(w, r)
		if err != nil {
			return cleanup(err)
		}
		fields = decoded
		content := fields["content"]
		if content == "" {
			return cleanup(errors.New("content or file is required"))
		}
		if int64(len(content)) > maxUploadBytes {
			return cleanup(errors.New("upload exceeds size limit"))
		}
		if _, err := io.WriteString(temporary, content); err != nil {
			return cleanup(err)
		}
	}
	if fields["content"] != "" && filename != "" {
		return cleanup(errors.New("content and file are mutually exclusive"))
	}
	if filename == "" {
		filename = filepath.Base(strings.TrimSpace(fields["filename"]))
	}
	if filename == "" || filename == "." || filename == string(filepath.Separator) {
		// A content= upload is an inline snippet the member typed; Slack
		// synthesizes a name when none is given rather than refusing, so a snippet
		// is named after its title, or "untitled" when it has neither. A file-part
		// upload still requires a real filename, which is what names its bytes.
		if strings.TrimSpace(fields["content"]) != "" {
			filename = defaultSnippetFilename(fields["title"])
		} else {
			return cleanup(errors.New("filename is required"))
		}
	}
	fieldMIME := strings.TrimSpace(fields["mime_type"])
	if fieldMIME != "" && mimeType != "" && fieldMIME != mimeType {
		return cleanup(errors.New("mime type fields disagree"))
	}
	if mimeType == "" {
		mimeType = fieldMIME
	}
	if mimeType == "" && filename != "" {
		mimeType = domain.InferMIMEType(filename)
	}
	if mimeType == "" {
		return cleanup(errors.New("mime type is required"))
	}
	if _, err := temporary.Seek(0, io.SeekStart); err != nil {
		return cleanup(err)
	}
	return spool, fields, filename, mimeType, nil
}

func readUploadField(part *multipart.Part) (string, error) {
	value, err := io.ReadAll(io.LimitReader(part, maxUploadFieldBytes+1))
	if err != nil {
		return "", err
	}
	if len(value) > maxUploadFieldBytes {
		return "", errors.New("multipart field exceeds size limit")
	}
	return string(value), nil
}

func copyUploadPart(destination *os.File, source io.Reader) error {
	start, err := destination.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	written, err := io.CopyN(destination, source, maxUploadBytes-start+1)
	if err == nil || written > maxUploadBytes {
		return errors.New("upload exceeds size limit")
	}
	if !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// defaultSnippetFilename names a content= snippet the caller left unnamed. Slack
// synthesizes one rather than refusing; the title is the natural choice, falling
// back to "untitled".
func defaultSnippetFilename(title string) string {
	base := filepath.Base(strings.TrimSpace(title))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "untitled"
	}
	return base
}

// snippetPreviewLimit bounds the lead of a snippet's text carried in the file
// response. Slack returns a bounded preview with a truncation flag and a line
// count; the exact byte bound Slack uses is not observable here, so a stable
// value is chosen and the truncation flag stays honest about it.
const snippetPreviewLimit = 200

// addSnippetFields augments a snippet's file response with the preview and line
// counts Slack carries for one, read through the access-checked OpenFile. A read
// failure leaves the fields absent rather than failing the response — the file
// object is still valid without them.
func (h Handler) addSnippetFields(ctx context.Context, principal auth.Principal, response map[string]any, file domain.File) {
	if !file.IsSnippet() {
		return
	}
	_, reader, err := h.Messages.OpenFile(ctx, principal.WorkspaceID, principal.UserID, file.ID)
	if err != nil {
		return
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, maxUploadBytes))
	if err != nil {
		return
	}
	text := string(data)
	lines := 0
	if text != "" {
		lines = strings.Count(text, "\n") + 1
	}
	preview := text
	truncated := false
	if len(preview) > snippetPreviewLimit {
		preview = preview[:snippetPreviewLimit]
		truncated = true
	}
	previewLines := 0
	if preview != "" {
		previewLines = strings.Count(preview, "\n") + 1
	}
	linesMore := lines - previewLines
	if linesMore < 0 {
		linesMore = 0
	}
	response["preview"] = preview
	response["preview_is_truncated"] = truncated
	response["lines"] = lines
	response["lines_more"] = linesMore
}

func normalizeReactionFields(fields map[string]string) (domain.ConversationID, domain.MessageTimestamp, string, error) {
	channel, timestamp, err := normalizeReactionTarget(fields)
	if err != nil {
		return "", "", "", err
	}
	name := strings.TrimSpace(fields["name"])
	if name == "" {
		// reactions.add/remove enumerate invalid_name for a missing emoji name.
		return "", "", "", decodeFailure("invalid_name", "name is required")
	}
	return channel, timestamp, name, nil
}

// normalizeStarTarget reads a stars.add/remove item: a channel with a message
// timestamp stars the message, and a channel alone stars the channel.
func normalizeStarTarget(fields map[string]string) (domain.ConversationID, domain.MessageTimestamp, error) {
	channel := strings.TrimSpace(fields["channel"])
	timestamp := strings.TrimSpace(fields["timestamp"])
	if channel == "" {
		return "", "", decodeFailure("no_item_specified", "channel is required")
	}
	if timestamp == "" {
		return domain.ConversationID(channel), "", nil
	}
	return normalizeReactionTarget(fields)
}

func normalizeReactionTarget(fields map[string]string) (domain.ConversationID, domain.MessageTimestamp, error) {
	channel := strings.TrimSpace(fields["channel"])
	timestamp := strings.TrimSpace(fields["timestamp"])
	// reactions.*, pins.* and stars.* all enumerate no_item_specified for a
	// missing item and bad_timestamp for one that is not a Slack timestamp.
	if channel == "" || timestamp == "" {
		return "", "", decodeFailure("no_item_specified", "channel and timestamp are required")
	}
	// The item is named by its identifier, so it is read with the identifier
	// parser the service uses. The bound parser accepted `1700000000`, which
	// the service then refused, and the caller was told invalid_arg_name.
	if _, err := domain.ParseMessageTimestamp(domain.MessageTimestamp(timestamp)); err != nil {
		return "", "", decodeFailure("bad_timestamp", "timestamp is not a Slack timestamp")
	}
	return domain.ConversationID(channel), domain.MessageTimestamp(timestamp), nil
}

func parseBoolField(value string) (bool, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || value == "false" || value == "0" {
		return false, nil
	}
	if value == "true" || value == "1" {
		return true, nil
	}
	return false, errors.New("boolean field is invalid")
}

// decodeCursor validates a wire list cursor and names the failure with the code
// the calling operation declares.
//
// A shared decoder cannot pick the code: `invalid_cursor` appears in only 6 of
// the 99 pinned enums, so emitting it everywhere leaked a code most operations
// forbid, while the endpoints that skipped validation altogether let
// domain.ErrInvalidCursor reach the service mapper — which then named only the
// service and store sentinels — so `?cursor=!!!!` was answered `fatal_error`, a handled
// input error presented as a server fault.
func decodeCursor(raw, invalidReason string) (domain.Cursor, error) {
	cursor := domain.Cursor(strings.TrimSpace(raw))
	if _, err := domain.DecodeListCursor(cursor); err != nil {
		return "", decodeFailure(invalidReason, "cursor is not a list cursor")
	}
	return cursor, nil
}

// decodeMessageCursor is decodeCursor for the keyset cursor the message-ordered
// collections mint.
func decodeMessageCursor(raw, invalidReason string) (domain.Cursor, error) {
	cursor := domain.Cursor(strings.TrimSpace(raw))
	if cursor == "" {
		return "", nil
	}
	if _, _, err := domain.DecodeMessageCursor(cursor); err != nil {
		return "", decodeFailure(invalidReason, "cursor is not a message cursor")
	}
	return cursor, nil
}

func decodeListRequestFields(fields map[string]string, invalidCursorReason string) (domain.PageRequest, error) {
	limit, err := clampLimit(fields["limit"], 100, 200)
	if err != nil {
		return domain.PageRequest{}, err
	}
	cursor, err := decodeCursor(fields["cursor"], invalidCursorReason)
	if err != nil {
		return domain.PageRequest{}, err
	}
	return domain.PageRequest{Limit: limit, Cursor: cursor}, nil
}

func (h Handler) postMessage(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeChatWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	message, err := h.postMessageValue(r, principal, fields, "")
	if err != nil {
		writeError(w, postMessageError(err))
		return
	}
	// The response's message is the same object history returns, so a bot's
	// post carries bot_id, bot_profile and team from the moment it is made.
	projected, err := h.projectMessage(r, principal, message)
	if err != nil {
		writeError(w, postMessageError(err))
		return
	}
	ts := slackTimestamp(message.CreatedAt)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": message.Conversation, "ts": ts, "message": projected})
}

func (h Handler) chatUnfurl(w http.ResponseWriter, r *http.Request) {
	// Pinned /chat.unfurl token parameter: "Requires scope: `links:write`". It used
	// to accept `chat:write`, which is the scope for posting a message, not for
	// attaching link previews to someone else's.
	principal, err := h.authenticate(r, auth.ScopeLinksWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// /chat.unfurl declares missing_unfurls for an absent `unfurls` and
	// invalid_arg_name only for a malformed one; the two used to be collapsed.
	// @slack/web-api 8.2.0 takes Work Object `metadata` in place of `unfurls`
	// (ChatUnfurlUnfurls | ChatUnfurlMetadata), so either one is the preview;
	// a metadata-only unfurl used to be refused missing_unfurls.
	hasUnfurls, hasMetadata := strings.TrimSpace(fields["unfurls"]) != "", strings.TrimSpace(fields["metadata"]) != ""
	if !hasUnfurls && !hasMetadata {
		writeError(w, "missing_unfurls")
		return
	}
	unfurls := make(map[string]string)
	if hasUnfurls {
		var rawUnfurls map[string]json.RawMessage
		if json.Unmarshal([]byte(fields["unfurls"]), &rawUnfurls) != nil || rawUnfurls == nil {
			writeError(w, "invalid_arg_name")
			return
		}
		for key, raw := range rawUnfurls {
			unfurls[key] = string(raw)
		}
	}
	if hasMetadata {
		entities, err := domain.UnfurlEntities(fields["metadata"])
		if err != nil {
			writeError(w, "invalid_arg_name")
			return
		}
		for link, entity := range entities {
			if _, both := unfurls[link]; both {
				writeError(w, "invalid_arg_name")
				return
			}
			unfurls[link] = entity
		}
	}
	// A message is named either by channel and ts or, as a link_shared event
	// hands it to the app, by source and unfurl_id. A composer unfurl names a
	// message that has not been posted, which this product never offers, so
	// there is nothing it could attach to.
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	timestamp := domain.MessageTimestamp(strings.TrimSpace(fields["ts"]))
	if unfurlID := strings.TrimSpace(fields["unfurl_id"]); unfurlID != "" {
		source := strings.TrimSpace(fields["source"])
		parsedChannel, parsedTimestamp, ok := domain.ParseUnfurlID(unfurlID)
		if (source != "" && source != "conversations_history") || !ok {
			writeError(w, "cannot_unfurl_url")
			return
		}
		channel, timestamp = parsedChannel, parsedTimestamp
	}
	if channel == "" || timestamp == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	prompt, prompted, ok := unfurlAuthPromptArguments(fields)
	if !ok {
		writeError(w, "invalid_arg_name")
		return
	}
	if _, err := h.Messages.Unfurl(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, channel, timestamp, unfurls); err != nil {
		// /chat.unfurl declares cannot_unfurl_url; message_not_found and
		// not_in_channel are not in its enum.
		if errors.Is(err, domain.ErrNotInConversation) || errors.Is(err, domain.ErrMessageAlreadyDeleted) {
			writeError(w, "cannot_unfurl_url")
			return
		}
		writeError(w, mapServiceError(err, "cannot_unfurl_url"))
		return
	}
	if prompted {
		if err := h.Messages.PromptUnfurlAuthentication(r.Context(), principal.WorkspaceID, principal.UserID, principal.AppID, channel, timestamp, prompt); err != nil {
			writeError(w, mapServiceError(err, "cannot_prompt"))
			return
		}
	}
	// The pinned success schema is exactly {"ok": true}: additionalProperties
	// is false, so the message this used to echo was outside the contract.
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// unfurlAuthPromptArguments reads chat.unfurl's user_auth_* arguments. Naming
// a message, a URL or blocks implies user_auth_required, as Slack documents;
// the URL must be one a member's browser can open, and the blocks must be a
// block array.
func unfurlAuthPromptArguments(fields map[string]string) (domain.UnfurlAuthPrompt, bool, bool) {
	prompt := domain.UnfurlAuthPrompt{Message: strings.TrimSpace(fields["user_auth_message"]), URL: strings.TrimSpace(fields["user_auth_url"])}
	required := false
	if raw := strings.TrimSpace(fields["user_auth_required"]); raw != "" {
		value, err := parseBoolField(raw)
		if err != nil {
			return domain.UnfurlAuthPrompt{}, false, false
		}
		required = value
	}
	if raw := strings.TrimSpace(fields["user_auth_blocks"]); raw != "" {
		blocks, err := domain.NormalizeBlocks([]byte(raw))
		if err != nil {
			return domain.UnfurlAuthPrompt{}, false, false
		}
		prompt.Blocks = blocks
	}
	if prompt.URL != "" {
		parsed, err := url.Parse(prompt.URL)
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			return domain.UnfurlAuthPrompt{}, false, false
		}
	}
	return prompt, required || prompt.Message != "" || prompt.URL != "" || prompt.Blocks != "", true
}

func (h Handler) meMessage(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeChatWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	message, err := h.postMessageValue(r, principal, fields, domain.MessageSubtypeMeMessage)
	if err != nil {
		writeError(w, postMessageError(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": message.Conversation, "ts": slackTimestamp(message.CreatedAt)})
}

func (h Handler) postEphemeral(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeChatWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if err := checkMessageLength(fields); err != nil {
		writeDecodeError(w, err)
		return
	}
	// markdown_text, parse, username, icon_emoji and icon_url are sent by
	// every pinned SDK's chat.postEphemeral and are read as chat.postMessage
	// reads them. They used to be ignored: a markdown-only message was refused
	// no_text and a custom identity was dropped without the scope it needs
	// ever being asked for.
	markdownText, err := messageMarkdownText(fields)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	parse, err := messageParse(fields, "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	username, iconEmoji, iconURL, err := messageAuthorship(principal, fields)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	text := fields["text"]
	if markdownText != "" {
		text = markdownText
	}
	blocks, blockErr := domain.NormalizeBlocks([]byte(fields["blocks"]))
	attachments, attachmentErr := domain.NormalizeAttachments([]byte(fields["attachments"]))
	switch {
	case strings.TrimSpace(fields["channel"]) == "":
		writeError(w, "channel_not_found")
		return
	case strings.TrimSpace(fields["user"]) == "":
		writeError(w, "user_not_in_channel")
		return
	case blockErr != nil:
		writeError(w, "invalid_blocks")
		return
	case attachmentErr != nil:
		writeError(w, "invalid_arg_name")
		return
	case strings.TrimSpace(text) == "" && domain.NoStructuredContent(blocks) && domain.NoStructuredContent(attachments):
		// /chat.postEphemeral declares no_text for a message with nothing to show.
		writeError(w, "no_text")
		return
	}
	// link_names is a boolean on chat.postEphemeral, as on chat.postMessage.
	// A value that is not one answers invalid_arg_name, the argument code
	// the method declares.
	linkNames, err := parseBoolField(fields["link_names"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	presentation := domain.EphemeralPresentation{
		LinkNames: linkNames, MarkdownText: markdownText != "", Parse: parse,
		Username: username, IconEmoji: iconEmoji, IconURL: iconURL,
	}
	value, err := h.Messages.PostEphemeralWithBlocksAndAttachments(r.Context(), principal.WorkspaceID, principal.UserID, domain.ConversationID(strings.TrimSpace(fields["channel"])), domain.UserID(strings.TrimSpace(fields["user"])), text, blocks, attachments, principal.AppID, domain.MessageTimestamp(strings.TrimSpace(fields["thread_ts"])), presentation)
	switch {
	case errors.Is(err, domain.ErrRecipientNotInConversation):
		writeError(w, "user_not_in_channel")
		return
	case errors.Is(err, domain.ErrThreadNotFound), errors.Is(err, domain.ErrInvalidTimestamp):
		// The enum declares no thread code; the thread named is not a
		// message of this channel.
		writeError(w, "channel_not_found")
		return
	case errors.Is(err, domain.ErrConversationAlreadyArchived):
		writeError(w, "is_archived")
		return
	case err != nil:
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	response := map[string]any{"ok": true, "message_ts": value.Timestamp}
	if value.Blocks != "" {
		response["message"] = map[string]any{"text": value.Text, "blocks": json.RawMessage(value.Blocks)}
	}
	if value.Attachments != "" && value.Attachments != "[]" {
		if response["message"] == nil {
			response["message"] = map[string]any{"text": value.Text}
		}
		response["message"].(map[string]any)["attachments"] = json.RawMessage(value.Attachments)
	}
	writeJSON(w, http.StatusOK, response)
}

// maxMessageTextRunes and maxMessageBodyBytes bound one stored message.
//
// `msg_too_long` is declared by every operation that writes a message —
// chat.postMessage, chat.postEphemeral, chat.update, chat.scheduleMessage and
// chat.meMessage — and was emitted by none of them, because no length was ever
// checked. An oversized body is not merely a large write: it is re-served in full
// by every later conversations.history, conversations.replies and search.messages
// read of that channel, so a single unbounded post turns a 51-byte GET into a
// response of hundreds of mebibytes.
//
// 40,000 characters is Slack's documented ceiling for a message body, and it is
// what msg_too_long names. The byte ceiling for `blocks`/`attachments` is derived
// from the same published limits — 50 blocks at 3,000 characters per text object
// is 150,000 characters — leaving room for the JSON framing around them without
// admitting an unbounded structured body.
const (
	maxMessageTextRunes = domain.MaxMessageTextRunes
	maxMessageBodyBytes = domain.MaxMessageBodyBytes
)

// checkMessageLength refuses a message body above the ceiling with the code the
// writing operations declare.
func checkMessageLength(fields map[string]string) error {
	if utf8.RuneCountInString(fields["text"]) > maxMessageTextRunes {
		return decodeFailure("msg_too_long", "message text exceeds the maximum length")
	}
	if len(fields["blocks"])+len(fields["attachments"]) > maxMessageBodyBytes {
		return decodeFailure("msg_too_long", "message blocks and attachments exceed the maximum length")
	}
	return nil
}

// messageMarkdownText reads markdown_text, which chat.postMessage,
// chat.postEphemeral and chat.update all take: Markdown in place of text,
// which may not be combined with text or blocks and is limited to 12,000
// characters (@slack/web-api 8.2.0 MarkdownText).
func messageMarkdownText(fields map[string]string) (string, error) {
	markdownText := fields["markdown_text"]
	if markdownText == "" {
		return "", nil
	}
	if fields["text"] != "" || strings.TrimSpace(fields["blocks"]) != "" {
		return "", decodeFailure("markdown_text_conflict", "markdown_text cannot be combined with text or blocks")
	}
	if utf8.RuneCountInString(markdownText) > 12000 {
		return "", decodeFailure("msg_too_long", "markdown_text exceeds the maximum length")
	}
	return markdownText, nil
}

// messageMetadataSender refuses message metadata from a token with no app:
// metadata is an app's, so only an app may attach it.
func messageMetadataSender(principal auth.Principal, fields map[string]string) error {
	if strings.TrimSpace(fields["metadata"]) != "" && principal.AppID == "" {
		return decodeFailure("metadata_must_be_sent_from_app", "message metadata requires an app token")
	}
	return nil
}

// messageParse reads parse, which accepts none or full on every message
// write; invalid names the argument code the calling operation declares.
func messageParse(fields map[string]string, invalid string) (string, error) {
	parse := strings.TrimSpace(fields["parse"])
	if parse != "" && parse != "none" && parse != "full" {
		return "", decodeFailure(invalid, "parse must be none or full")
	}
	return parse, nil
}

// messageAuthorship reads username, icon_emoji and icon_url, the custom
// identity chat.postMessage and chat.postEphemeral take. Only an app holding
// chat:write.customize may present one, and icon_emoji overrides icon_url.
func messageAuthorship(principal auth.Principal, fields map[string]string) (string, string, string, error) {
	username := strings.TrimSpace(fields["username"])
	iconEmoji := strings.TrimSpace(fields["icon_emoji"])
	iconURL := strings.TrimSpace(fields["icon_url"])
	if username != "" || iconEmoji != "" || iconURL != "" {
		if principal.AppID == "" || !principal.HasScope(auth.ScopeChatWriteCustomize) {
			return "", "", "", decodeFailure("missing_scope", "message customization requires chat:write.customize")
		}
	}
	if iconEmoji != "" {
		iconURL = ""
	}
	return username, iconEmoji, iconURL, nil
}

func (h Handler) postMessageValue(r *http.Request, principal auth.Principal, fields map[string]string, subtype domain.MessageSubtype) (domain.Message, error) {
	// The service rejects an empty channel as ErrInvalidMessage, which
	// postMessageError renames `no_text` — so a request with text and no channel
	// was told its text was missing. Every sibling (normalizeHistoryRequest,
	// listPins, closeConversation) validates the channel in the handler, and
	// /chat.postMessage and /chat.meMessage both declare channel_not_found.
	if strings.TrimSpace(fields["channel"]) == "" {
		return domain.Message{}, decodeFailure("channel_not_found", "channel is required")
	}
	if err := checkMessageLength(fields); err != nil {
		return domain.Message{}, err
	}
	markdownText, err := messageMarkdownText(fields)
	if err != nil {
		return domain.Message{}, err
	}
	if err := messageMetadataSender(principal, fields); err != nil {
		return domain.Message{}, err
	}
	parse, err := messageParse(fields, "invalid_arguments")
	if err != nil {
		return domain.Message{}, err
	}
	optionalBool := func(name string) (*bool, error) {
		raw := strings.TrimSpace(fields[name])
		if raw == "" {
			return nil, nil
		}
		value, parseErr := parseBoolField(raw)
		if parseErr != nil {
			return nil, decodeFailure("invalid_arguments", name+" must be boolean")
		}
		return &value, nil
	}
	replyBroadcast, err := optionalBool("reply_broadcast")
	if err != nil {
		return domain.Message{}, err
	}
	linkNames, err := optionalBool("link_names")
	if err != nil {
		return domain.Message{}, err
	}
	mrkdwn, err := optionalBool("mrkdwn")
	if err != nil {
		return domain.Message{}, err
	}
	unfurlLinks, err := optionalBool("unfurl_links")
	if err != nil {
		return domain.Message{}, err
	}
	unfurlMedia, err := optionalBool("unfurl_media")
	if err != nil {
		return domain.Message{}, err
	}
	// as_user is a legacy argument. A user token always posts as its user,
	// so as_user=true asks for what the token already does; a bot token posts
	// as its bot either way. Refusing it with as_user_not_supported broke
	// every user-token client that still sends it, which Slack does not.
	if _, err := optionalBool("as_user"); err != nil {
		return domain.Message{}, err
	}
	username, iconEmoji, iconURL, err := messageAuthorship(principal, fields)
	if err != nil {
		return domain.Message{}, err
	}
	blocks, err := domain.NormalizeBlocks([]byte(fields["blocks"]))
	if err != nil {
		return domain.Message{}, domain.ErrInvalidBlocks
	}
	attachments, err := domain.NormalizeAttachments([]byte(fields["attachments"]))
	if err != nil {
		return domain.Message{}, domain.ErrInvalidMessage
	}
	text := fields["text"]
	if markdownText != "" {
		text = markdownText
	}
	channel, err := h.resolvePostChannel(r.Context(), principal, fields["channel"])
	if err != nil {
		return domain.Message{}, err
	}
	var botID domain.BotID
	if principal.TokenType.IsBot() {
		botID = principal.BotID
	}
	return h.Messages.PostMessageAs(
		r.Context(),
		principal.WorkspaceID,
		principal.UserID,
		domain.MessagePostRequest{
			Conversation: channel,
			BotID:        botID,
			WritePublic:  principal.TokenType.IsBot() && principal.HasScope(auth.ScopeChatWritePublic),
			Text:         text, Blocks: blocks, Attachments: attachments, Metadata: fields["metadata"],
			ThreadTimestamp: domain.MessageTimestamp(strings.TrimSpace(fields["thread_ts"])),
			IdempotencyKey:  strings.TrimSpace(r.Header.Get("Idempotency-Key")), AppID: principal.AppID,
			MarkdownText: markdownText != "", ReplyBroadcast: replyBroadcast != nil && *replyBroadcast,
			Parse: parse, MrkdwnDisabled: mrkdwn != nil && !*mrkdwn, LinkNames: linkNames != nil && *linkNames,
			UnfurlLinks: unfurlLinks, UnfurlMedia: unfurlMedia,
			Username: username, IconEmoji: iconEmoji, IconURL: iconURL, Subtype: subtype,
			FunctionExecutionID: principal.FunctionExecutionID,
		},
	)
}

// postMessageError names the failure of a message mutation. `chat.postMessage`
// and its siblings enumerate `channel_not_found`, `is_archived`, `no_text`,
// `msg_too_long` and `invalid_blocks`; none of them enumerate
// `invalid_arguments`, so a rejected message body is reported as `no_text` when
// it carries no renderable content and `invalid_blocks` when the supplied
// blocks or attachments are unusable.
func postMessageError(err error) string {
	// A refusal raised by the handler's own decoding already names the code its
	// operation declares (msg_too_long, channel_not_found); renaming it here would
	// discard the reason the request was refused.
	var typed decodeError
	if errors.As(err, &typed) {
		return typed.code
	}
	if errors.Is(err, store.ErrNotFound) {
		return "channel_not_found"
	}
	if errors.Is(err, domain.ErrConversationAlreadyArchived) {
		return "is_archived"
	}
	if errors.Is(err, domain.ErrInvalidMessage) {
		return "no_text"
	}
	if errors.Is(err, domain.ErrInvalidBlocks) {
		return "invalid_blocks"
	}
	if errors.Is(err, domain.ErrThreadNotFound) {
		return "thread_not_found"
	}
	return mapServiceError(err, "channel_not_found")
}

func (h Handler) updateMessage(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeChatWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if err := checkMessageLength(fields); err != nil {
		writeDecodeError(w, err)
		return
	}
	conversation, timestamp := strings.TrimSpace(fields["channel"]), strings.TrimSpace(fields["ts"])
	text, hasText := fields["text"]
	rawBlocks, hasBlocks := fields["blocks"]
	rawAttachments, hasAttachments := fields["attachments"]
	blocks, blockErr := domain.NormalizeBlocks([]byte(rawBlocks))
	attachments, attachmentErr := domain.NormalizeAttachments([]byte(rawAttachments))
	if blockErr != nil {
		writeError(w, "invalid_blocks")
		return
	}
	if conversation == "" || timestamp == "" || attachmentErr != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	// markdown_text, metadata, parse, reply_broadcast and file_ids are sent by
	// every pinned SDK's chat.update and used to be ignored: a markdown-only
	// edit was refused no_text, and the others changed nothing. Each is read
	// as chat.postMessage reads it.
	markdownText, err := messageMarkdownText(fields)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if err := messageMetadataSender(principal, fields); err != nil {
		writeDecodeError(w, err)
		return
	}
	parse, err := messageParse(fields, "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	replyBroadcast, err := parseBoolField(fields["reply_broadcast"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	fileIDs, hasFileIDs, err := fileIDsArgument(fields["file_ids"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	metadata, hasMetadata := fields["metadata"]
	hasMetadata = hasMetadata && strings.TrimSpace(metadata) != ""
	if !hasText && !hasBlocks && !hasAttachments && markdownText == "" && !hasMetadata && !replyBroadcast && !hasFileIDs {
		// /chat.update declares no_text for an update that carries no content.
		writeError(w, "no_text")
		return
	}
	// chat.update's link_names is a string in the pinned schema, defaulting
	// to none; clients send it as a boolean (python-slack-sdk's chat_update
	// types it bool). none, an omitted value and the false forms leave the
	// text as written.
	linkNames := false
	if raw := strings.TrimSpace(fields["link_names"]); !strings.EqualFold(raw, "none") {
		linkNames, err = parseBoolField(raw)
		if err != nil {
			writeError(w, "invalid_arg_name")
			return
		}
	}
	patch := domain.MessagePatch{LinkNames: linkNames, Parse: parse, AppID: principal.AppID, ReplyBroadcast: replyBroadcast}
	if hasText {
		patch.Text = &text
	}
	if markdownText != "" {
		patch.Text, patch.MarkdownText = &markdownText, true
	}
	if hasBlocks {
		patch.Blocks = &blocks
	}
	if hasAttachments {
		patch.Attachments = &attachments
	}
	if hasMetadata {
		patch.Metadata = &metadata
	}
	if hasFileIDs {
		patch.FileIDs = &fileIDs
	}
	message, err := h.Messages.UpdateMessage(r.Context(), principal.WorkspaceID, principal.UserID, domain.ConversationID(conversation), domain.MessageTimestamp(timestamp), patch)
	switch {
	case errors.Is(err, domain.ErrMessageNotOwned):
		// Slack's own code for editing somebody else's message; no_permission
		// named a scope problem the caller does not have.
		writeError(w, "cant_update_message")
		return
	case errors.Is(err, domain.ErrInvalidFile):
		// A file_ids list that is not a list of files.
		writeError(w, "invalid_arg_name")
		return
	case errors.Is(err, domain.ErrInvalidMessage):
		// An edit that would leave the message with nothing to show.
		writeError(w, "no_text")
		return
	case err != nil:
		writeError(w, mapServiceError(err, "message_not_found"))
		return
	}
	projected, err := h.projectMessage(r, principal, message)
	if err != nil {
		writeError(w, mapServiceError(err, "message_not_found"))
		return
	}
	ts := slackTimestamp(message.CreatedAt)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": message.Conversation, "ts": ts, "text": message.Text, "message": projected})
}

// fileIDsArgument reads chat.update's file_ids: a comma-separated list, the
// form python slack_sdk sends, or a JSON array, which the list-field decoding
// has already joined. An empty value is an absent one.
func fileIDsArgument(raw string) ([]domain.FileID, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, false, nil
	}
	values := strings.Split(raw, ",")
	ids := make([]domain.FileID, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, false, decodeFailure("invalid_arg_name", "file_ids must name files")
		}
		ids = append(ids, domain.FileID(value))
	}
	return ids, true, nil
}

func (h Handler) startMessageStream(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.messageStreamRequest(w, r)
	if !ok {
		return
	}
	channel := strings.TrimSpace(fields["channel"])
	threadTimestamp := strings.TrimSpace(fields["thread_ts"])
	if channel == "" || threadTimestamp == "" {
		writeError(w, "invalid_arguments")
		return
	}
	message, err := h.Messages.StartMessageStream(r.Context(), principal.WorkspaceID, principal.UserID, domain.MessageStreamStart{
		Conversation: domain.ConversationID(channel), ThreadTimestamp: domain.MessageTimestamp(threadTimestamp),
		AppID: principal.AppID, BotID: principal.BotID, RecipientTeamID: domain.WorkspaceID(strings.TrimSpace(fields["recipient_team_id"])),
		RecipientUserID: domain.UserID(strings.TrimSpace(fields["recipient_user_id"])),
		MarkdownText:    fields["markdown_text"], Chunks: fields["chunks"],
		TaskDisplayMode: fields["task_display_mode"], Username: fields["username"],
		IconEmoji: fields["icon_emoji"], IconURL: fields["icon_url"],
	})
	if err != nil {
		writeError(w, messageStreamError(err))
		return
	}
	writeJSON(w, http.StatusOK, messageStreamResponse(h.origin(r), message, false))
}

func (h Handler) appendMessageStream(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.messageStreamRequest(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(fields["channel"]) == "" || strings.TrimSpace(fields["ts"]) == "" ||
		(fields["markdown_text"] == "" && strings.TrimSpace(fields["chunks"]) == "") {
		writeError(w, "invalid_arguments")
		return
	}
	message, err := h.Messages.AppendMessageStream(r.Context(), principal.WorkspaceID, principal.UserID, domain.MessageStreamMutation{
		Conversation: domain.ConversationID(strings.TrimSpace(fields["channel"])),
		Timestamp:    domain.MessageTimestamp(strings.TrimSpace(fields["ts"])), AppID: principal.AppID,
		MarkdownText: fields["markdown_text"], Chunks: fields["chunks"],
	})
	if err != nil {
		writeError(w, messageStreamError(err))
		return
	}
	writeJSON(w, http.StatusOK, messageStreamResponse(h.origin(r), message, false))
}

func (h Handler) stopMessageStream(w http.ResponseWriter, r *http.Request) {
	principal, fields, ok := h.messageStreamRequest(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(fields["channel"]) == "" || strings.TrimSpace(fields["ts"]) == "" {
		writeError(w, "invalid_arguments")
		return
	}
	message, err := h.Messages.StopMessageStream(r.Context(), principal.WorkspaceID, principal.UserID, domain.MessageStreamMutation{
		Conversation: domain.ConversationID(strings.TrimSpace(fields["channel"])),
		Timestamp:    domain.MessageTimestamp(strings.TrimSpace(fields["ts"])), AppID: principal.AppID,
		MarkdownText: fields["markdown_text"], Chunks: fields["chunks"], Blocks: fields["blocks"], Metadata: fields["metadata"],
	})
	if err != nil {
		writeError(w, messageStreamError(err))
		return
	}
	writeJSON(w, http.StatusOK, messageStreamResponse(h.origin(r), message, true))
}

func messageStreamResponse(origin string, message domain.Message, includeMessage bool) map[string]any {
	response := map[string]any{"ok": true, "channel": message.Conversation, "ts": slackTimestamp(message.CreatedAt)}
	var state domain.MessageStreamState
	if json.Unmarshal([]byte(message.StreamState), &state) == nil && len(state.Warnings) != 0 {
		response["warning"] = strings.Join(state.Warnings, ",")
		response["response_metadata"] = map[string]any{"warnings": state.Warnings}
	}
	if includeMessage {
		response["message"] = messageResponse(origin, message)
	}
	return response
}

func (h Handler) messageStreamRequest(w http.ResponseWriter, r *http.Request) (auth.Principal, map[string]string, bool) {
	principal, err := h.authenticate(r, auth.ScopeChatWrite)
	if err != nil {
		writeAuthError(w, err)
		return auth.Principal{}, nil, false
	}
	if !principal.TokenType.IsBot() || principal.AppID == "" {
		writeError(w, "not_allowed_token_type")
		return auth.Principal{}, nil, false
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return auth.Principal{}, nil, false
	}
	if utf8.RuneCountInString(fields["markdown_text"]) > domain.MaxStreamMarkdownRunes {
		writeError(w, "msg_too_long")
		return auth.Principal{}, nil, false
	}
	return principal, fields, true
}

func messageStreamError(err error) string {
	switch {
	case errors.Is(err, domain.ErrMissingStreamRecipientTeam):
		return "missing_recipient_team_id"
	case errors.Is(err, domain.ErrMissingStreamRecipientUser):
		return "missing_recipient_user_id"
	case errors.Is(err, domain.ErrInvalidStreamChunks):
		return "invalid_chunks"
	case errors.Is(err, domain.ErrMessageNotStreaming):
		return "message_not_in_streaming_state"
	case errors.Is(err, domain.ErrMessageNotOwnedByApp):
		return "message_not_owned_by_app"
	case errors.Is(err, domain.ErrInvalidTimestamp), errors.Is(err, domain.ErrInvalidMessageStream):
		return "invalid_arguments"
	case errors.Is(err, domain.ErrNotInConversation):
		return "not_in_channel"
	case errors.Is(err, store.ErrNotFound):
		return "message_not_found"
	default:
		return mapServiceError(err, "channel_not_found")
	}
}

func (h Handler) deleteMessage(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeChatWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	conversation, timestamp := strings.TrimSpace(fields["channel"]), strings.TrimSpace(fields["ts"])
	if conversation == "" || timestamp == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	message, err := h.Messages.Delete(r.Context(), principal.WorkspaceID, principal.UserID, domain.ConversationID(conversation), domain.MessageTimestamp(timestamp))
	if errors.Is(err, domain.ErrMessageNotOwned) {
		writeError(w, "cant_delete_message")
		return
	}
	if err != nil {
		writeError(w, mapServiceError(err, "message_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": message.Conversation, "ts": slackTimestamp(message.CreatedAt)})
}

func scheduledMessageResponse(value domain.ScheduledMessage) map[string]any {
	response := map[string]any{"id": value.ID, "channel_id": value.Channel, "post_at": value.PostAt.Unix(), "date_created": value.CreatedAt.Unix(), "text": value.Text}
	if value.ThreadTimestamp != "" {
		response["thread_ts"] = value.ThreadTimestamp
	}
	return addScheduledRichContent(response, value)
}

func scheduledMessagePayloadResponse(value domain.ScheduledMessage) map[string]any {
	response := map[string]any{"text": value.Text, "type": "delayed_message"}
	if value.BotID != "" {
		response["bot_id"] = value.BotID
		response["subtype"] = "bot_message"
	}
	if value.ThreadTimestamp != "" {
		response["thread_ts"] = value.ThreadTimestamp
	}
	return addScheduledRichContent(response, value)
}

func addScheduledRichContent(response map[string]any, value domain.ScheduledMessage) map[string]any {
	if value.Blocks != "" {
		response["blocks"] = json.RawMessage(value.Blocks)
	}
	if value.Attachments != "" && value.Attachments != "[]" {
		response["attachments"] = json.RawMessage(value.Attachments)
	}
	return response
}

func (h Handler) scheduleMessage(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeChatWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if err := checkMessageLength(fields); err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	textValue := strings.TrimSpace(fields["text"])
	markdownText, err := messageMarkdownText(fields)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if markdownText != "" {
		textValue = markdownText
	}
	if err := messageMetadataSender(principal, fields); err != nil {
		writeDecodeError(w, err)
		return
	}
	blocks, blockErr := domain.NormalizeBlocks([]byte(fields["blocks"]))
	attachments, attachmentErr := domain.NormalizeAttachments([]byte(fields["attachments"]))
	rawPostAt := strings.TrimSpace(fields["post_at"])
	postAt, postAtErr := strconv.ParseInt(rawPostAt, 10, 64)
	optionalBoolean := func(name string) (*bool, bool) {
		raw := strings.TrimSpace(fields[name])
		if raw == "" {
			return nil, true
		}
		value, parseErr := parseBoolField(raw)
		return &value, parseErr == nil
	}
	replyBroadcast, replyBroadcastOK := optionalBoolean("reply_broadcast")
	// as_user is read and then ignored, as chat.postMessage does: a user token
	// posts as its user, a bot token as its bot.
	_, asUserOK := optionalBoolean("as_user")
	linkNames, linkNamesOK := optionalBoolean("link_names")
	unfurlLinks, unfurlLinksOK := optionalBoolean("unfurl_links")
	unfurlMedia, unfurlMediaOK := optionalBoolean("unfurl_media")
	parse := strings.TrimSpace(fields["parse"])
	// A post_at that is present but not a positive whole Unix time is the
	// pinned invalid_time, not a generic argument error.
	if rawPostAt != "" && (postAtErr != nil || postAt <= 0) {
		writeError(w, "invalid_time")
		return
	}
	if blockErr != nil {
		writeError(w, "invalid_blocks")
		return
	}
	if channel == "" || (textValue == "" && domain.NoStructuredContent(blocks) && domain.NoStructuredContent(attachments)) || attachmentErr != nil || rawPostAt == "" ||
		!replyBroadcastOK || !asUserOK || !linkNamesOK || !unfurlLinksOK || !unfurlMediaOK ||
		(parse != "" && parse != "none" && parse != "full") {
		writeError(w, "invalid_arguments")
		return
	}
	// chat.scheduleMessage takes the same channel forms chat.postMessage does:
	// an ID, a name, or a user ID for the direct conversation with them.
	channel, err = h.resolvePostChannel(r.Context(), principal, string(channel))
	if err != nil {
		var refused decodeError
		if errors.As(err, &refused) {
			writeError(w, refused.code)
			return
		}
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	state := domain.MessageStreamState{
		MarkdownText: markdownText != "", ReplyBroadcast: replyBroadcast != nil && *replyBroadcast,
		Parse: parse, LinkNames: linkNames != nil && *linkNames, UnfurlLinks: unfurlLinks, UnfurlMedia: unfurlMedia,
	}
	encodedState, err := json.Marshal(state)
	if err != nil {
		writeError(w, "internal_error")
		return
	}
	streamState := ""
	if string(encodedState) != "{}" {
		streamState = string(encodedState)
	}
	value, err := h.Messages.ScheduleMessageAs(r.Context(), principal.WorkspaceID, principal.UserID, domain.ScheduledMessageRequest{
		Channel: channel, Text: textValue, Blocks: blocks, Attachments: attachments,
		Metadata: fields["metadata"], StreamState: streamState,
		ThreadTimestamp: domain.MessageTimestamp(strings.TrimSpace(fields["thread_ts"])),
		PostAt:          time.Unix(postAt, 0).UTC(), AppID: principal.AppID, BotID: principal.BotID,
		CredentialHash: scheduledMessageOwner(principal),
	})
	if err != nil {
		if errors.Is(err, domain.ErrScheduledTimeInPast) {
			writeError(w, "time_in_past")
			return
		}
		if errors.Is(err, domain.ErrScheduledTimeTooFar) {
			writeError(w, "time_too_far")
			return
		}
		if errors.Is(err, domain.ErrScheduledTooMany) {
			writeError(w, "restricted_too_many")
			return
		}
		if errors.Is(err, domain.ErrConversationAlreadyArchived) {
			writeError(w, "is_archived")
			return
		}
		writeError(w, mapServiceError(err, "channel_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": value.Channel, "post_at": strconv.FormatInt(value.PostAt.Unix(), 10), "scheduled_message_id": value.ID, "message": scheduledMessagePayloadResponse(value)})
}

func (h Handler) scheduledMessagesList(w http.ResponseWriter, r *http.Request) {
	// /chat.scheduledMessages.list declares `security: [{slackAuth: ["none"]}]`
	// and its token parameter reads "Requires scope: `none`". Enforcing chat:write
	// refused a token that may read scheduled messages but not write them.
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// team_id picks the workspace of an organization-wide token. The
	// organization here is the token's own workspace, so it may name only
	// that one; it used to be ignored, so a team the token cannot see listed
	// the token's own schedules as if they were that team's.
	if teamID := strings.TrimSpace(fields["team_id"]); teamID != "" && domain.WorkspaceID(teamID) != principal.WorkspaceID {
		writeError(w, "invalid_arg_name")
		return
	}
	limit, err := clampLimit(fields["limit"], 100, 1000)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	cursor, err := decodeCursor(fields["cursor"], "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	parseRange := func(name string) (time.Time, error) {
		raw := strings.TrimSpace(fields[name])
		if raw == "" {
			return time.Time{}, nil
		}
		seconds, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || seconds < 0 {
			return time.Time{}, errors.New("invalid scheduled-message range")
		}
		return time.Unix(seconds, 0).UTC(), nil
	}
	oldest, oldestErr := parseRange("oldest")
	latest, latestErr := parseRange("latest")
	if oldestErr != nil || latestErr != nil || (!oldest.IsZero() && !latest.IsZero() && !oldest.Before(latest)) {
		writeError(w, "invalid_arguments")
		return
	}
	page, err := h.Messages.ScheduledMessagesForCredential(r.Context(), principal.WorkspaceID, principal.UserID, domain.ScheduledMessageQuery{
		CredentialHash: scheduledMessageOwner(principal),
		Channel:        domain.ConversationID(strings.TrimSpace(fields["channel"])),
		Oldest:         oldest,
		Latest:         latest,
		Page:           domain.PageRequest{Limit: limit, Cursor: cursor},
	})
	if err != nil {
		// A channel filter naming no channel the caller can see is the
		// pinned invalid_channel; it used to be reported as fatal_error.
		writeError(w, mapServiceError(err, "invalid_channel"))
		return
	}
	items := make([]map[string]any, 0, len(page.Items))
	for _, value := range page.Items {
		items = append(items, scheduledMessageResponse(value))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scheduled_messages": items, "response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}})
}

// scheduledMessageOwner is who a Web API caller schedules, lists and deletes
// messages as: its bot, or its member and app. See
// domain.ScheduledMessageOwner.
func scheduledMessageOwner(principal auth.Principal) string {
	bot := principal.BotID
	if principal.TokenType == domain.TokenUser {
		bot = ""
	}
	return domain.ScheduledMessageOwner(principal.WorkspaceID, principal.UserID, principal.AppID, bot)
}

func (h Handler) deleteScheduledMessage(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeChatWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	id := domain.ScheduledMessageID(strings.TrimSpace(fields["scheduled_message_id"]))
	if channel == "" || id == "" {
		writeError(w, "invalid_arguments")
		return
	}
	if err := h.Messages.DeleteScheduledMessageForCredential(r.Context(), principal.WorkspaceID, principal.UserID, scheduledMessageOwner(principal), channel, id); err != nil {
		writeError(w, mapServiceError(err, "invalid_scheduled_message_id"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func userGroupResponse(value domain.UserGroup, includeUsers bool) map[string]any {
	users := make([]string, 0, len(value.Users))
	for _, user := range value.Users {
		users = append(users, string(user))
	}
	channels := make([]string, 0, len(value.Channels))
	for _, channel := range value.Channels {
		channels = append(channels, string(channel))
	}
	// The pinned objs_subteam requires prefs, auto_type and deleted_by, which
	// were absent. Nothing here provisions a group automatically, so auto_type
	// is null; a group's default channels are all reported under channels,
	// because no conversation here has a legacy G-prefixed group identifier.
	result := map[string]any{"id": value.ID, "team_id": value.WorkspaceID, "is_usergroup": true, "is_subteam": true, "name": value.Name, "description": value.Description, "handle": value.Handle, "is_external": false, "date_create": value.CreatedAt.Unix(), "date_update": value.UpdatedAt.Unix(), "date_delete": int64(0), "auto_provision": false, "enterprise_subteam_id": "", "created_by": value.Creator, "updated_by": value.UpdatedBy, "user_count": len(users),
		"auto_type": nil, "deleted_by": nil, "channel_count": len(channels), "prefs": map[string]any{"channels": channels, "groups": []string{}}}
	if !value.DeletedAt.IsZero() {
		result["date_delete"] = value.DeletedAt.Unix()
		// Disabling is the only change that sets date_delete, and it records
		// who made it as the group's last updater.
		result["deleted_by"] = value.UpdatedBy
	}
	if includeUsers {
		result["users"] = users
	}
	return result
}

func (h Handler) createUserGroup(w http.ResponseWriter, r *http.Request) {
	h.mutateUserGroup(w, r, userGroupPermissionDenied, func(p auth.Principal, f map[string]string) (domain.UserGroup, error) {
		return h.Messages.CreateUserGroup(r.Context(), p.WorkspaceID, p.UserID, f["name"], f["handle"], f["description"], parseIDList[domain.ConversationID](f["channels"]))
	})
}
func (h Handler) updateUserGroup(w http.ResponseWriter, r *http.Request) {
	h.mutateUserGroup(w, r, userGroupPermissionDenied, func(p auth.Principal, f map[string]string) (domain.UserGroup, error) {
		return h.Messages.UpdateUserGroup(r.Context(), p.WorkspaceID, p.UserID, domain.UserGroupID(strings.TrimSpace(f["usergroup"])), f["name"], f["handle"], f["description"], parseIDList[domain.ConversationID](f["channels"]))
	})
}
func (h Handler) enableUserGroup(w http.ResponseWriter, r *http.Request) {
	h.toggleUserGroup(w, r, true)
}
func (h Handler) disableUserGroup(w http.ResponseWriter, r *http.Request) {
	h.toggleUserGroup(w, r, false)
}
func (h Handler) toggleUserGroup(w http.ResponseWriter, r *http.Request, enabled bool) {
	// usergroups.disable declares permission_denied; usergroups.enable's pinned
	// enum does not, and keeps no_permission.
	denied := userGroupPermissionDenied
	if enabled {
		denied = userGroupNoPermission
	}
	h.mutateUserGroup(w, r, denied, func(p auth.Principal, f map[string]string) (domain.UserGroup, error) {
		return h.Messages.SetUserGroupEnabled(r.Context(), p.WorkspaceID, p.UserID, domain.UserGroupID(strings.TrimSpace(f["usergroup"])), enabled)
	})
}

// userGroupPermissionDenied and userGroupNoPermission name a member who is not
// allowed to change user groups: permission_denied is what usergroups.create,
// update, disable and users.update declare for it.
func userGroupPermissionDenied(w http.ResponseWriter) { writeError(w, "permission_denied") }
func userGroupNoPermission(w http.ResponseWriter)     { writeError(w, "no_permission") }

func (h Handler) mutateUserGroup(w http.ResponseWriter, r *http.Request, denied func(http.ResponseWriter), operation func(auth.Principal, map[string]string) (domain.UserGroup, error)) {
	principal, err := h.authenticate(r, auth.ScopeUserGroupsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// team_id selects the workspace of an organization-wide token, so it may
	// name only this one; see namesForeignTeam.
	if namesForeignTeam(fields, principal) {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := operation(principal, fields)
	if errors.Is(err, domain.ErrNotWorkspaceAdmin) {
		denied(w)
		return
	}
	if err != nil {
		writeError(w, mapServiceError(err, "usergroup_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "usergroup": userGroupResponse(value, true)})
}
func (h Handler) listUserGroups(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeUserGroupsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// team_id selects the workspace of an organization-wide token, so it may
	// name only this one; see namesForeignTeam.
	if namesForeignTeam(fields, principal) {
		writeError(w, "invalid_arg_name")
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// These were raw `== "true"` comparisons, so the documented boolean form
	// `include_users=1` was silently read as false and the `users` array was omitted
	// from a response that reported success.
	includeDisabled, err := parseBoolField(fields["include_disabled"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	includeUsers, err := parseBoolField(fields["include_users"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	page, err := h.Messages.ListUserGroups(r.Context(), principal.WorkspaceID, principal.UserID, includeDisabled, request)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	items := make([]map[string]any, 0, len(page.Groups))
	for _, value := range page.Groups {
		items = append(items, userGroupResponse(value, includeUsers))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "usergroups": items, "has_more": page.HasMore, "response_metadata": map[string]string{"next_cursor": string(page.NextCursor)}})
}
func (h Handler) userGroupUsers(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeUserGroupsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	group := domain.UserGroupID(strings.TrimSpace(fields["usergroup"]))
	if group == "" {
		// `usergroup` is required:true; forwarding "" made the store answer for no
		// group at all.
		writeError(w, "invalid_arg_name")
		return
	}
	if namesForeignTeam(fields, principal) {
		writeError(w, "invalid_arg_name")
		return
	}
	// include_disabled answers for a disabled group; it was ignored, so a
	// disabled group's members were listed whatever the caller asked.
	includeDisabled, err := parseBoolField(fields["include_disabled"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	values, err := h.Messages.UserGroupUsers(r.Context(), principal.WorkspaceID, principal.UserID, group, includeDisabled)
	if err != nil {
		writeError(w, mapServiceError(err, "usergroup_not_found"))
		return
	}
	users := make([]string, 0, len(values))
	for _, value := range values {
		users = append(users, string(value))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "users": users})
}
func (h Handler) updateUserGroupUsers(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeUserGroupsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	// team_id selects the workspace of an organization-wide token, so it may
	// name only this one; see namesForeignTeam.
	if namesForeignTeam(fields, principal) {
		writeError(w, "invalid_arg_name")
		return
	}
	// Both `usergroup` and `users` are required:true in the pinned contract. An
	// absent `users` used to be read as the empty list, so a request that omitted
	// the mandatory argument removed every member and answered `"ok":true`. Absent
	// is distinguished from present-and-empty so that deliberately emptying a group
	// remains possible.
	group := domain.UserGroupID(strings.TrimSpace(fields["usergroup"]))
	if group == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	raw, present := fields["users"]
	if !present {
		writeError(w, "invalid_arg_name")
		return
	}
	users := parseIDList[domain.UserID](raw)
	if users == nil || (len(users) == 0 && strings.TrimSpace(raw) != "" && strings.TrimSpace(raw) != "[]") {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.SetUserGroupUsers(r.Context(), principal.WorkspaceID, principal.UserID, group, users)
	if errors.Is(err, domain.ErrNotWorkspaceAdmin) {
		userGroupPermissionDenied(w)
		return
	}
	if err != nil {
		writeError(w, mapServiceError(err, "usergroup_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "usergroup": userGroupResponse(value, true)})
}

func (h Handler) adminUserGroupAddChannels(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUserGroupsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channels := parseIDList[domain.ConversationID](fields["channel_ids"])
	groupID := strings.TrimSpace(fields["usergroup"])
	if groupID == "" {
		groupID = strings.TrimSpace(fields["usergroup_id"])
	}
	if len(channels) == 0 || groupID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if len(channels) > domain.MaxUserGroupDefaultChannels {
		writeError(w, "invalid_channels_limit")
		return
	}
	if err := h.Messages.AddUserGroupChannels(r.Context(), principal.WorkspaceID, principal.UserID, domain.UserGroupID(groupID), channels); err != nil {
		writeError(w, mapServiceError(err, "usergroup_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminUserGroupAddTeams(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminTeamsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	groupID := strings.TrimSpace(fields["usergroup_id"])
	if groupID == "" {
		groupID = strings.TrimSpace(fields["usergroup"])
	}
	parts := strings.Split(fields["team_ids"], ",")
	teams := make([]domain.WorkspaceID, 0, len(parts))
	for _, part := range parts {
		if value := strings.TrimSpace(part); value != "" {
			teams = append(teams, domain.WorkspaceID(value))
		}
	}
	if groupID == "" || len(teams) == 0 {
		writeError(w, "invalid_arg_name")
		return
	}
	// Same organization constraint as admin.conversations.setTeams. The service
	// enforces it too; naming it here keeps the client-visible code stable and the
	// two admin.*Teams handlers from diverging again.
	if _, ok := foreignWorkspace(teams, principal.WorkspaceID); ok {
		writeError(w, "invalid_team")
		return
	}
	if err := h.Messages.AdminAddUserGroupTeams(r.Context(), principal.WorkspaceID, principal.UserID, domain.UserGroupID(groupID), teams); err != nil {
		writeError(w, mapServiceError(err, "usergroup_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) adminUserGroupRemoveChannels(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUserGroupsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channels := parseIDList[domain.ConversationID](fields["channel_ids"])
	groupID := strings.TrimSpace(fields["usergroup"])
	if groupID == "" {
		groupID = strings.TrimSpace(fields["usergroup_id"])
	}
	if len(channels) == 0 || groupID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.RemoveUserGroupChannels(r.Context(), principal.WorkspaceID, principal.UserID, domain.UserGroupID(groupID), channels); err != nil {
		writeError(w, mapServiceError(err, "usergroup_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
func (h Handler) adminUserGroupListChannels(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminUserGroupsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	groupID := strings.TrimSpace(fields["usergroup"])
	if groupID == "" {
		groupID = strings.TrimSpace(fields["usergroup_id"])
	}
	if groupID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	channels, err := h.Messages.UserGroupChannels(r.Context(), principal.WorkspaceID, principal.UserID, domain.UserGroupID(groupID))
	if err != nil {
		writeError(w, mapServiceError(err, "usergroup_not_found"))
		return
	}
	values := make([]string, 0, len(channels))
	channelObjects := make([]map[string]any, 0, len(channels))
	for _, channel := range channels {
		values = append(values, string(channel))
		channelObjects = append(channelObjects, map[string]any{"id": channel})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel_ids": values, "channels": channelObjects})
}

func (h Handler) adminTeamSettingsInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminTeamsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	value, err := h.Messages.WorkspaceInfo(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "team": workspaceSettingsResponse(value)})
}

func (h Handler) adminTeamSettingsSetName(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminTeamsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["name"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.AdminSetWorkspaceName(r.Context(), principal.WorkspaceID, principal.UserID, fields["name"])
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "team": map[string]any{"id": value.ID, "name": value.Name, "description": value.Description}})
}

func (h Handler) adminTeamSettingsSetDescription(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminTeamsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.AdminSetWorkspaceDescription(r.Context(), principal.WorkspaceID, principal.UserID, fields["description"])
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "team": map[string]any{"id": value.ID, "name": value.Name, "description": value.Description, "discoverability": value.Discoverability}})
}

func (h Handler) adminTeamSettingsSetDiscoverability(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminTeamsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.AdminSetWorkspaceDiscoverability(r.Context(), principal.WorkspaceID, principal.UserID, domain.WorkspaceDiscoverability(strings.TrimSpace(fields["discoverability"])))
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "team": map[string]any{"id": value.ID, "name": value.Name, "description": value.Description, "discoverability": value.Discoverability, "icon_url": value.IconURL}})
}

func (h Handler) adminTeamSettingsSetIcon(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminTeamsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["image_url"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.AdminSetWorkspaceIcon(r.Context(), principal.WorkspaceID, principal.UserID, fields["image_url"])
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "team": workspaceSettingsResponse(value)})
}

func (h Handler) adminTeamSettingsSetDefaultChannels(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminTeamsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	channels := parseIDList[domain.ConversationID](fields["channel_ids"])
	if len(channels) == 0 {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.AdminSetWorkspaceDefaultChannels(r.Context(), principal.WorkspaceID, principal.UserID, channels)
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "team": workspaceSettingsResponse(value)})
}

func workspaceSettingsResponse(value domain.Workspace) map[string]any {
	channels := make([]string, 0, len(value.DefaultChannelIDs))
	for _, channel := range value.DefaultChannelIDs {
		channels = append(channels, string(channel))
	}
	return map[string]any{"id": value.ID, "name": value.Name, "description": value.Description, "discoverability": value.Discoverability, "icon_url": value.IconURL, "default_channels": channels}
}

func (h Handler) adminTeamsCreate(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminTeamsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	discoverability := domain.WorkspaceDiscoverability(strings.TrimSpace(fields["team_discoverability"]))
	value, err := h.Messages.AdminCreateWorkspace(r.Context(), principal.WorkspaceID, principal.UserID, fields["team_domain"], fields["team_name"], fields["team_description"], discoverability)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "team": value.ID})
}

func (h Handler) adminTeamsList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminTeamsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	value, err := h.Messages.WorkspaceInfo(r.Context(), principal.WorkspaceID, principal.UserID)
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "teams": []map[string]any{{"id": value.ID, "name": value.Name}}})
}

func (h Handler) adminTeamsAdminsList(w http.ResponseWriter, r *http.Request) {
	h.adminTeamsRoleList(w, r, domain.WorkspaceRoleAdmin)
}
func (h Handler) adminTeamsOwnersList(w http.ResponseWriter, r *http.Request) {
	h.adminTeamsRoleList(w, r, domain.WorkspaceRoleOwner)
}
func (h Handler) adminTeamsRoleList(w http.ResponseWriter, r *http.Request, role domain.WorkspaceRole) {
	principal, err := h.authenticate(r, auth.ScopeAdminTeamsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	request, err := decodeListRequestFields(fields, "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	page, err := h.Messages.AdminTeamUsers(r.Context(), principal.WorkspaceID, principal.UserID, role, request)
	if err != nil {
		writeError(w, mapServiceError(err, "fatal_error"))
		return
	}
	ids := make([]string, 0, len(page.Users))
	for _, value := range page.Users {
		ids = append(ids, string(value.ID))
	}
	response := map[string]any{"ok": true, "response_metadata": map[string]any{"next_cursor": page.NextCursor}, "has_more": page.HasMore}
	if role == domain.WorkspaceRoleAdmin {
		response["admin_ids"] = ids
	} else if role == domain.WorkspaceRoleOwner {
		response["owner_ids"] = ids
	} else {
		panic("unsupported workspace role")
	}
	writeJSON(w, http.StatusOK, response)
}

// parseCallUsers reads a calls-API `users` argument: Slack documents a JSON
// array of objects, each naming a member by `slack_id` or an external
// participant by `external_id` with `display_name` and `avatar_url`. A plain
// comma-separated list of member IDs is also accepted. An external_id used to
// be taken for a member ID, so every external participant was dropped.
func parseCallUsers(raw string) ([]domain.CallParticipant, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "[") {
		var participants []struct {
			SlackID     string `json:"slack_id"`
			ExternalID  string `json:"external_id"`
			DisplayName string `json:"display_name"`
			AvatarURL   string `json:"avatar_url"`
		}
		if err := json.Unmarshal([]byte(raw), &participants); err != nil {
			return nil, err
		}
		result := make([]domain.CallParticipant, 0, len(participants))
		for _, participant := range participants {
			result = append(result, domain.CallParticipant{
				SlackID:  domain.UserID(strings.TrimSpace(participant.SlackID)),
				External: domain.ExternalCallParticipant{ExternalID: participant.ExternalID, DisplayName: participant.DisplayName, AvatarURL: participant.AvatarURL},
			})
		}
		return result, nil
	}
	parts := strings.Split(raw, ",")
	result := make([]domain.CallParticipant, 0, len(parts))
	for _, part := range parts {
		if value := strings.TrimSpace(part); value != "" {
			result = append(result, domain.CallParticipant{SlackID: domain.UserID(value)})
		}
	}
	return result, nil
}

// callResponse renders a call as Slack's Call object. `users` is a list of
// participant objects — {"slack_id"} for a member, {"external_id",
// "display_name", "avatar_url"} for anyone else — which the official SDKs
// model (Java's CallParticipant); a list of bare IDs failed to decode.
func callResponse(value domain.Call) map[string]any {
	users := make([]map[string]any, 0, len(value.Participants)+len(value.ExternalParticipants))
	for _, user := range value.Participants {
		users = append(users, map[string]any{"slack_id": string(user)})
	}
	for _, external := range value.ExternalParticipants {
		participant := map[string]any{"external_id": external.ExternalID}
		if external.DisplayName != "" {
			participant["display_name"] = external.DisplayName
		}
		if external.AvatarURL != "" {
			participant["avatar_url"] = external.AvatarURL
		}
		users = append(users, participant)
	}
	result := map[string]any{"id": value.ID, "external_unique_id": value.ExternalUniqueID, "external_display_id": value.ExternalDisplayID, "join_url": value.JoinURL, "desktop_app_join_url": value.DesktopAppJoinURL, "title": value.Title, "created_by": value.CreatedBy, "date_start": value.StartedAt.Unix(), "users": users}
	if !value.EndedAt.IsZero() {
		result["date_end"] = value.EndedAt.Unix()
		result["duration"] = value.DurationSeconds
	}
	return result
}

func (h Handler) addCall(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeCallsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	started := time.Time{}
	if raw := strings.TrimSpace(fields["date_start"]); raw != "" {
		seconds, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || seconds <= 0 {
			writeError(w, "invalid_arg_name")
			return
		}
		started = time.Unix(seconds, 0).UTC()
	}
	participants, err := parseCallUsers(fields["users"])
	if err != nil {
		writeError(w, "invalid_arguments")
		return
	}
	// Pinned /calls.add created_by: "When this method is called with a user
	// token, the created_by field is optional and defaults to the authed user
	// of the token. Otherwise, the field is required." It was ignored, so a
	// call a bot registered for a member was attributed to the bot.
	createdBy := domain.UserID(strings.TrimSpace(fields["created_by"]))
	if createdBy == "" && isBotPrincipal(principal) {
		writeError(w, "invalid_arguments")
		return
	}
	value, err := h.Messages.AddCall(r.Context(), principal.WorkspaceID, principal.UserID, fields["external_unique_id"], fields["external_display_id"], fields["join_url"], fields["desktop_app_join_url"], fields["title"], started, participants, createdBy)
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_arguments"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "call": callResponse(value)})
}
func (h Handler) endCall(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeCallsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	duration := int64(0)
	if strings.TrimSpace(fields["duration"]) != "" {
		duration, err = strconv.ParseInt(strings.TrimSpace(fields["duration"]), 10, 64)
	}
	if err != nil || strings.TrimSpace(fields["id"]) == "" || duration < 0 {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.EndCall(r.Context(), principal.WorkspaceID, principal.UserID, domain.CallID(strings.TrimSpace(fields["id"])), duration); err != nil {
		writeError(w, mapServiceError(err, "call_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
func (h Handler) callInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeCallsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.GetCall(r.Context(), principal.WorkspaceID, principal.UserID, domain.CallID(strings.TrimSpace(fields["id"])))
	if err != nil {
		writeError(w, mapServiceError(err, "call_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "call": callResponse(value)})
}
func (h Handler) updateCall(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeCallsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	id := domain.CallID(strings.TrimSpace(fields["id"]))
	if id == "" {
		// endCall, callInfo and calls.participants.* all require a non-empty id;
		// calls.update forwarded "".
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.UpdateCall(r.Context(), principal.WorkspaceID, principal.UserID, id, fields["title"], fields["join_url"], fields["desktop_app_join_url"])
	if err != nil {
		writeError(w, mapServiceError(err, "call_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "call": callResponse(value)})
}
func (h Handler) addCallParticipants(w http.ResponseWriter, r *http.Request) {
	h.changeCallParticipantsHTTP(w, r, true)
}
func (h Handler) removeCallParticipants(w http.ResponseWriter, r *http.Request) {
	h.changeCallParticipantsHTTP(w, r, false)
}
func (h Handler) changeCallParticipantsHTTP(w http.ResponseWriter, r *http.Request, add bool) {
	principal, err := h.authenticate(r, auth.ScopeCallsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["id"]) == "" || strings.TrimSpace(fields["users"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	id := domain.CallID(strings.TrimSpace(fields["id"]))
	users, err := parseCallUsers(fields["users"])
	if err != nil {
		writeError(w, "invalid_arguments")
		return
	}
	if add {
		err = h.Messages.AddCallParticipants(r.Context(), principal.WorkspaceID, principal.UserID, id, users)
	} else {
		err = h.Messages.RemoveCallParticipants(r.Context(), principal.WorkspaceID, principal.UserID, id, users)
	}
	if err != nil {
		writeError(w, mapServiceError(err, "call_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) getPermalink(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	channel := domain.ConversationID(strings.TrimSpace(fields["channel"]))
	timestamp := domain.MessageTimestamp(strings.TrimSpace(fields["message_ts"]))
	if channel == "" || timestamp == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	permalink, err := h.Messages.Permalink(r.Context(), principal.WorkspaceID, principal.UserID, channel, timestamp)
	if err != nil {
		writeError(w, mapServiceError(err, "message_not_found"))
		return
	}
	// The service answers the path; Slack's permalink is an absolute URL.
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channel": channel, "permalink": h.absoluteURL(r, permalink)})
}

func messageResponse(origin string, message domain.Message) map[string]any {
	result := map[string]any{"type": "message", "user": message.AuthorID, "text": message.Text, "ts": slackTimestamp(message.CreatedAt)}
	for field, value := range domain.ChannelNoticeFields(message) {
		result[field] = value
	}
	// Slack's message object reports an edit through `edited`, and clients
	// render "(edited)" from it. It was absent from every method that returns
	// a message, so no caller could tell an edited message from an untouched
	// one. The durable subtype travels for the same reason; the subtypes
	// derived from other state (file_share below, thread_broadcast from the
	// stream projection) keep overriding it, because they are computed facts
	// about this same message.
	if !message.EditedAt.IsZero() {
		result["edited"] = map[string]any{"user": string(message.EditedBy), "ts": slackTimestamp(message.EditedAt)}
	}
	if message.Subtype != "" {
		result["subtype"] = string(message.Subtype)
	}
	if len(message.Files) > 0 {
		files := make([]map[string]any, 0, len(message.Files))
		for _, file := range message.Files {
			files = append(files, slackobject.File(origin, file))
		}
		result["subtype"] = "file_share"
		result["upload"] = true
		result["files"] = files
	}
	if message.AppID != "" {
		result["app_id"] = message.AppID
	}
	var stream domain.MessageStreamState
	if bot := message.PostingBot(); bot != "" {
		result["bot_id"] = bot
	}
	if json.Unmarshal([]byte(message.StreamState), &stream) == nil {
		if stream.Username != "" {
			result["username"] = stream.Username
		}
		if stream.IconEmoji != "" {
			result["icons"] = map[string]string{"emoji": stream.IconEmoji}
		} else if stream.IconURL != "" {
			result["icons"] = map[string]string{"image_48": stream.IconURL}
		}
	}
	if message.ReplyBroadcast {
		result["subtype"] = "thread_broadcast"
		result["reply_broadcast"] = true
	}
	// `thread_ts` used to be emitted unconditionally, so a non-threaded message
	// serialised as `"thread_ts": ""`, which the strictly typed SDK models (Java
	// Message.threadTs, the Deno typed responses) parse as a timestamp.
	if message.ThreadTimestamp != "" {
		result["thread_ts"] = message.ThreadTimestamp
	}
	// Blocks cleared with an explicit [] read back as [], which is what
	// chat.update's own response says.
	if message.Blocks != "" {
		result["blocks"] = json.RawMessage(message.Blocks)
	}
	if attachments := messageAttachmentsWithUnfurls(message); attachments != nil {
		result["attachments"] = attachments
	}
	if message.Metadata != "" {
		result["metadata"] = json.RawMessage(message.Metadata)
	}
	return result
}

// messageAttachmentsWithUnfurls is the message's attachments array as Slack
// returns it: the attachments the poster supplied, then one attachment per
// app unfurl, marked is_app_unfurl and naming the link it previews in
// app_unfurl_url. Slack has no separate unfurls member on a message - this
// used to answer one, which no client reads - so an app unfurl was invisible
// to every API reader. Unfurls follow the order their links appear in the
// message.
func messageAttachmentsWithUnfurls(message domain.Message) json.RawMessage {
	if len(message.Unfurls) == 0 {
		if domain.NoStructuredContent(message.Attachments) {
			return nil
		}
		return json.RawMessage(message.Attachments)
	}
	var attachments []map[string]json.RawMessage
	if !domain.NoStructuredContent(message.Attachments) && json.Unmarshal([]byte(message.Attachments), &attachments) != nil {
		return json.RawMessage(message.Attachments)
	}
	position := make(map[string]int)
	for index, link := range domain.LinksInMessage(message.Text, message.Blocks) {
		position[link] = index
	}
	links := make([]string, 0, len(message.Unfurls))
	for link := range message.Unfurls {
		links = append(links, link)
	}
	slices.SortFunc(links, func(left, right string) int {
		leftAt, leftFound := position[left]
		rightAt, rightFound := position[right]
		switch {
		case leftFound && rightFound && leftAt != rightAt:
			return leftAt - rightAt
		case leftFound != rightFound:
			if leftFound {
				return -1
			}
			return 1
		}
		return strings.Compare(left, right)
	})
	for _, link := range links {
		var unfurl map[string]json.RawMessage
		if json.Unmarshal([]byte(message.Unfurls[link]), &unfurl) != nil || unfurl == nil {
			continue
		}
		encodedLink, _ := json.Marshal(link)
		unfurl["app_unfurl_url"] = encodedLink
		unfurl["is_app_unfurl"] = json.RawMessage("true")
		attachments = append(attachments, unfurl)
	}
	encoded, err := json.Marshal(attachments)
	if err != nil {
		return json.RawMessage(message.Attachments)
	}
	return encoded
}

// mapServiceError names a handled service failure with an error code the
// operation's pinned `default` enum declares. Every Slack Web API failure is a
// handled failure, so the caller pairs this with writeError, which answers HTTP
// 200; the status code is deliberately not part of the result so that a handled
// error can never be reported as a transport failure.
//
// notFound names the missing referent (`channel_not_found`, `user_not_found`,
// …). Callers that need a specific argument-rejection code use
// mapServiceErrorNamed; the default is `invalid_arg_name`, which the pinned
// snapshot declares for every operation that declares an error enum at all
// except admin.conversations.* and reactions.get.
// mapAdminError names a failure from an admin.* method whose pinned enum declares
// `not_an_admin`: admin.conversations.delete, .disconnectShared,
// .getConversationPrefs, .setConversationPrefs and .search. An authorization
// failure on those operations is a role failure, and reporting it as the generic
// `no_permission` hides which grant is missing.
//
// Two failures reach it: domain.ErrNotWorkspaceAdmin, the role denial every
// admin.* method raises for an actor whose durable membership is not an
// administrator or owner, and domain.ErrMessageNotOwned, an ownership denial.
// Both land in the permission branch of mapServiceErrorNamed below.
func mapAdminError(err error, notFoundReason string) string {
	if reason := mapServiceError(err, notFoundReason); reason != "no_permission" {
		return reason
	}
	return "not_an_admin"
}

func mapServiceError(err error, notFoundReason string) string {
	return mapServiceErrorNamed(err, notFoundReason, "invalid_arg_name", "")
}

// mapServiceErrorExists names a failure for an operation whose own pinned enum
// declares a collision code. A collision code is always operation-specific —
// `already_reacted`, `already_pinned`, `already_starred` and `name_taken` each
// appear in one to five of the 99 pinned enums, never in all of them — so the
// shared mapper cannot guess one, and guessing `already_reacted` for every
// caller reported a reaction failure from pins.add, bookmarks, usergroups, emoji,
// invite requests, OAuth clients and external identities alike.
func mapServiceErrorExists(err error, notFoundReason, existsReason string) string {
	return mapServiceErrorNamed(err, notFoundReason, "invalid_arg_name", existsReason)
}

// mapServiceErrorNamed names a failure from the chat service.
//
// Classification is by domain sentinel only. It used to also test the gRPC
// status code, which was a workaround for a transport that dropped sentinels on
// the wire; internal/modules/chat/transport/grpc now carries the sentinel key in
// a status detail and restores it exactly, so errors.Is is true in both
// compositions. The status-code tests were not merely redundant — a code is
// coarser than a sentinel, so they misclassified:
//
//   - codes.AlreadyExists is store.ErrAlreadyExists as well as
//     domain.ErrEmojiAlreadyExists, so a duplicate reaction was reported as
//     `emoji_already_exists`, a code no pinned operation declares for
//     reactions.add, instead of the `already_reacted` its enum does declare;
//   - codes.Aborted is store.ErrConflict, store.ErrLeaseConflict and
//     store.ErrIdempotencyConflict, so the code test shadowed the
//     ErrIdempotencyConflict branch below and answered `hash_conflict` where the
//     idempotency contract requires `rate_limited`.
func mapServiceErrorNamed(err error, notFoundReason, invalidReason, existsReason string) string {
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, domain.ErrSlashCommandNotFound) || errors.Is(err, domain.ErrWebhookTriggerSecret) || errors.Is(err, domain.ErrAssistantThreadNotFound) {
		return notFoundReason
	}
	// The person an operation names is missing, as distinct from the
	// conversation it acts on: every enum that can say so declares
	// user_not_found.
	if errors.Is(err, domain.ErrUserNotFound) {
		return "user_not_found"
	}
	if errors.Is(err, store.ErrScheduledMessageLimit) || errors.Is(err, domain.ErrScheduledTooMany) || errors.Is(err, store.ErrScheduledStatusLimit) || errors.Is(err, domain.ErrScheduledStatusLimit) {
		return "restricted_too_many"
	}
	if errors.Is(err, domain.ErrInvalidBlocks) {
		return "invalid_blocks"
	}
	if errors.Is(err, domain.ErrInvalidMessage) || errors.Is(err, domain.ErrInvalidTimestamp) || errors.Is(err, domain.ErrInvalidMessageTimestamp) || errors.Is(err, domain.ErrInvalidConversation) || errors.Is(err, domain.ErrInvalidReaction) || errors.Is(err, domain.ErrInvalidFile) || errors.Is(err, domain.ErrInvalidProfile) || errors.Is(err, domain.ErrInvalidProfileField) || errors.Is(err, domain.ErrInvalidScheduledStatus) || errors.Is(err, domain.ErrInvalidSnooze) || errors.Is(err, domain.ErrInvalidCall) || errors.Is(err, domain.ErrInvalidUserGroup) || errors.Is(err, domain.ErrInvalidEphemeral) || errors.Is(err, domain.ErrInvalidEmoji) || errors.Is(err, domain.ErrInvalidEmojiImage) || errors.Is(err, domain.ErrInvalidView) || errors.Is(err, domain.ErrInvalidDialog) || errors.Is(err, domain.ErrInvalidBot) || errors.Is(err, domain.ErrInvalidConversationPrefs) || errors.Is(err, domain.ErrInvalidRemoteFile) || errors.Is(err, domain.ErrInvalidInviteRequest) || errors.Is(err, domain.ErrInvalidSharedInvite) || errors.Is(err, domain.ErrInvalidAppApproval) || errors.Is(err, domain.ErrInvalidIntegrationLogs) || errors.Is(err, domain.ErrInvalidOAuth) || errors.Is(err, domain.ErrInvalidOAuthClient) || errors.Is(err, domain.ErrBadOAuthClientSecret) || errors.Is(err, store.ErrOAuthRedirectMismatch) || errors.Is(err, domain.ErrInvalidBookmark) || errors.Is(err, store.ErrInvalidConversationType) || errors.Is(err, store.ErrInvalidAppApproval) || errors.Is(err, domain.ErrInvalidCanvas) || errors.Is(err, domain.ErrCanvasTooLarge) || errors.Is(err, domain.ErrInvalidList) || errors.Is(err, domain.ErrInvalidListTemplate) || errors.Is(err, domain.ErrInvalidEntity) || errors.Is(err, domain.ErrInvalidExternalUpload) || errors.Is(err, store.ErrInvalidArgument) || errors.Is(err, domain.ErrInvalidAccessLog) || errors.Is(err, domain.ErrInvalidMigration) || errors.Is(err, domain.ErrInvalidReminder) || errors.Is(err, domain.ErrInvalidSlackbotResponse) || errors.Is(err, domain.ErrInvalidMemberPreference) || errors.Is(err, domain.ErrInvalidReminderRequest) || errors.Is(err, domain.ErrInvalidLaterReminder) || errors.Is(err, domain.ErrInvalidTodo) || errors.Is(err, domain.ErrInvalidActivitySavedView) || errors.Is(err, domain.ErrInvalidSidebarSection) || errors.Is(err, domain.ErrReminderTimeInPast) || errors.Is(err, domain.ErrInvalidSearch) || errors.Is(err, domain.ErrInvalidWorkflowStep) || errors.Is(err, domain.ErrInvalidTriggerConfig) || errors.Is(err, domain.ErrInvalidWorkspace) || errors.Is(err, domain.ErrInvalidAppResponse) || errors.Is(err, domain.ErrInvalidTrigger) || errors.Is(err, domain.ErrTriggerExchanged) || errors.Is(err, domain.ErrTriggerExpired) || errors.Is(err, store.ErrTriggerExchanged) || errors.Is(err, store.ErrTriggerExpired) || errors.Is(err, domain.ErrViewPushLimit) || errors.Is(err, domain.ErrSlashCommandInThread) || errors.Is(err, domain.ErrInvalidAssistantThread) || errors.Is(err, domain.ErrAppNotDistributable) || errors.Is(err, domain.ErrInvalidExternalAuthProvider) || errors.Is(err, domain.ErrExternalAuthConnection) {
		return invalidReason
	}
	if errors.Is(err, domain.ErrAppInteractionUnavailable) {
		return "fatal_error"
	}
	// An information barrier is a refusal about who may reach whom, which is
	// neither a malformed request nor a member who is not here. Reporting it as
	// either would send the caller looking for the wrong thing.
	if errors.Is(err, domain.ErrBarrieredFromMember) {
		return "barriered_from_member"
	}
	// The two guest tiers are reported separately because the pinned enums for
	// conversations.join and conversations.invite declare both codes, and they
	// say different things: user_is_ultra_restricted tells the caller the
	// person is confined to a single channel, which no other code does.
	if errors.Is(err, domain.ErrUserIsUltraRestricted) {
		return "user_is_ultra_restricted"
	}
	if errors.Is(err, domain.ErrUserIsRestricted) {
		return "user_is_restricted"
	}
	if errors.Is(err, domain.ErrEmojiAlreadyExists) {
		return "emoji_already_exists"
	}
	// Each of these is raised by one operation family and names the code that
	// family's contract declares for it.
	switch {
	case errors.Is(err, domain.ErrSnoozeNotActive):
		return "snooze_not_active"
	case errors.Is(err, domain.ErrSnoozeTooLong):
		return "too_long"
	case errors.Is(err, domain.ErrReminderUnparseable):
		return "cannot_parse"
	case errors.Is(err, domain.ErrNotStarred):
		return "not_starred"
	case errors.Is(err, domain.ErrUserGroupNameTaken):
		return "name_already_exists"
	case errors.Is(err, domain.ErrUserGroupHandleTaken):
		return "handle_already_exists"
	case errors.Is(err, domain.ErrIneligibleGroupMember):
		return "invalid_user"
	case errors.Is(err, domain.ErrSingleChannelGroupMember):
		return "single_channel_guests_cannot_be_added"
	case errors.Is(err, domain.ErrInvalidUserGroupUsers):
		return "invalid_users"
	case errors.Is(err, domain.ErrCannotUnfurlURL):
		return "cannot_unfurl_url"
	}
	// domain.ErrNotWorkspaceAdmin is the role denial raised by every admin.*
	// method. It belongs in the permission branch so mapAdminError can name it
	// `not_an_admin` on the five operations whose pinned enum declares that code,
	// while every other operation reports `no_permission`, which 66 pinned enums
	// declare and which is the closest code those operations do declare.
	if errors.Is(err, domain.ErrMessageNotOwned) || errors.Is(err, domain.ErrNotWorkspaceAdmin) {
		return "no_permission"
	}
	// A refusal to change the primary owner is not a permission failure — the
	// actor holds the authority — so it must not be reported as one, or an
	// administrator is told they lack a right they actually have. Slack names
	// it cannot_modify_primary_owner on every method that can reach it.
	if errors.Is(err, domain.ErrPrimaryOwner) || errors.Is(err, domain.ErrLastWorkspaceOwner) {
		return "cannot_modify_primary_owner"
	}
	if errors.Is(err, domain.ErrMessageAlreadyDeleted) {
		return "message_not_found"
	}
	if errors.Is(err, domain.ErrInvalidPresence) {
		return "invalid_presence"
	}
	if errors.Is(err, domain.ErrBlobUnavailable) {
		return "file_storage_unavailable"
	}
	// A cursor that reaches the store unvalidated is still a client argument, not
	// a server fault. Every route validates its own cursor now; this keeps a
	// future one from falling through to `fatal_error`.
	if errors.Is(err, domain.ErrInvalidCursor) {
		return invalidReason
	}
	// A membership requirement the pinned contract states: 9 enums declare
	// not_in_channel, and it was reachable from no route.
	if errors.Is(err, domain.ErrNotInConversation) {
		return "not_in_channel"
	}
	// The channel's posting permissions refused a member who may read it. Slack's
	// chat.postMessage enum declares restricted_action for exactly this — "a team
	// preference prevents the authenticated user from posting" — and it is not a
	// membership or argument failure.
	if errors.Is(err, domain.ErrConversationPostingRestricted) {
		return "restricted_action"
	}
	// A function an administrator restricted is refused the same way: the builder
	// may act in general but not with this resource, which is restricted_action.
	if errors.Is(err, domain.ErrFunctionUseRestricted) {
		return "restricted_action"
	}
	if errors.Is(err, domain.ErrTriggerTypeRestricted) {
		return "restricted_action"
	}
	// The workspace's "who can create private channels" policy refused the
	// member. conversations.create and admin.conversations.create both declare
	// restricted_action for "a team preference prevents" this.
	if errors.Is(err, domain.ErrPrivateChannelCreationRestricted) {
		return "restricted_action"
	}
	// An app whose access control list does not admit the member, or not in
	// this channel, is refused the same way.
	if errors.Is(err, domain.ErrAppUseRestricted) {
		return "restricted_action"
	}
	if errors.Is(err, domain.ErrCannotInviteSelf) {
		return "cant_invite_self"
	}
	if errors.Is(err, store.ErrAlreadyExists) {
		if existsReason != "" {
			return existsReason
		}
		// The caller named no collision code, so this operation's enum declares
		// none. Reporting the collision as a rejected argument is the closest
		// code such an operation does declare; naming another operation's
		// collision code would not be.
		return invalidReason
	}
	if errors.Is(err, store.ErrConflict) {
		return "hash_conflict"
	}
	if errors.Is(err, store.ErrBookmarkLimit) {
		return "too_many_bookmarks"
	}
	if errors.Is(err, store.ErrInvalidInviteRequest) {
		return invalidReason
	}
	// No Web API method sets the workspace policy, but the seam can carry the
	// refusal, and it is the caller's argument at fault, not the server.
	if errors.Is(err, domain.ErrInvalidWorkspacePolicy) {
		return invalidReason
	}
	// An expired invitation is not a malformed request: nothing the caller can
	// correct will make it work, and a new invitation is the only remedy.
	if errors.Is(err, domain.ErrInvitationExpired) {
		return "invitation_expired"
	}
	// Ending a huddle removes everyone else from it, so only the person who
	// started it or an administrator may. That is an authorization answer, not
	// a malformed request.
	if errors.Is(err, domain.ErrHuddleNotOwned) {
		return "not_allowed"
	}
	// An invitation somebody else already decided is not a malformed request:
	// the caller did nothing wrong and retrying cannot help.
	// A duration outside Slack's range is a caller mistake with its own
	// documented code, and a conversation type that cannot carry a policy is a
	// refusal rather than a missing channel.
	if errors.Is(err, domain.ErrInvalidRetentionDuration) {
		return "invalid_duration"
	}
	if errors.Is(err, domain.ErrRetentionNotSupported) {
		return "channel_type_not_supported"
	}
	if errors.Is(err, domain.ErrSharedInviteSettled) {
		return "already_resolved"
	}
	// A connected organization the host has restricted from inviting further
	// organizations. Slack answers external invitation refusals with a
	// permission code rather than a not-found.
	if errors.Is(err, domain.ErrExternalInviteNotPermitted) {
		return "not_allowed"
	}
	// The channel is full. Slack documents this as a hard capacity, so it is
	// reported as one rather than as a temporary failure to retry.
	if errors.Is(err, domain.ErrSlackConnectFull) {
		return "too_many_teams"
	}
	// An Idempotency-Key replayed with a different body is a permanently
	// unsatisfiable request: the recorded body will never match. It used to be
	// reported as `rate_limited`, which is the one Slack code whose handling is
	// defined by the HTTP layer rather than the body — python-slack-sdk's
	// RateLimitErrorRetryHandler, node-slack-sdk's rateLimitedErrorRetryHandler
	// and the Java SDK all key on status 429 and Retry-After. Emitted at 200 with
	// no header it told every SDK either to retry forever or to treat a caller
	// mistake as an opaque failure. `rate_limited` is reserved for a real limiter
	// answering 429 with Retry-After; the conflict is named as what it is, a
	// request argument that contradicts a previous one.
	if errors.Is(err, store.ErrIdempotencyConflict) {
		return "invalid_arg_name"
	}
	// apps.connections.open answers the connection limit itself, with 429 and
	// Retry-After. This classification only keeps the sentinel from reading
	// as fatal_error should another route ever surface it.
	if errors.Is(err, store.ErrSocketModeConnectionLimit) {
		return "socket_mode_unavailable"
	}
	// Both of these are storage-engine outcomes the layer below is expected to
	// absorb: the service retries a taken message microsecond on the next one,
	// and the SQL repositories retry a serialization failure, a deadlock victim
	// or a lost leader under their contention loop. Reaching the transport means
	// the retry was exhausted or the path has none, so the request was well formed
	// and the server did not complete it. `internal_error` is the pinned name for
	// exactly that, and keeping it distinct from `fatal_error` is the point of
	// these sentinels: an operator reading the wire can tell a classified engine
	// failure from an outcome nothing has classified. `rate_limited` is not used
	// here — it is the one Slack code whose handling is defined by HTTP 429 and
	// Retry-After, and this transport answers 200.
	if errors.Is(err, store.ErrMessageTimestampTaken) || errors.Is(err, store.ErrTransient) {
		return "internal_error"
	}
	if errors.Is(err, domain.ErrAppCredentialKeyUnavailable) {
		return "fatal_error"
	}
	return "fatal_error"
}

// parseBoolFields reads several optional booleans through the one boolean parser
// in this package. It replaces parseOptionalBooleans, which hard-coded an arity
// of exactly three and re-implemented parseBoolField with a different accepted
// set.
func parseBoolFields(fields map[string]string, names ...string) ([]bool, error) {
	values := make([]bool, len(names))
	for index, name := range names {
		value, err := parseBoolField(fields[name])
		if err != nil {
			return nil, err
		}
		values[index] = value
	}
	return values, nil
}

const maxRequestBody = 4 << 20

type decodedProfile struct {
	Strings          map[string]string
	StatusExpiration *int64
	// Fields carries custom profile field values when the request set them; it is
	// nil when the profile JSON had no fields object, so a request touching only
	// standard fields does not clear a member's custom values.
	Fields    []domain.UserProfileFieldValue
	HasFields bool
}

func decodeProfileJSON(raw string) (decodedProfile, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil || fields == nil {
		return decodedProfile{}, errors.New("profile must be a JSON object")
	}
	values := make(map[string]string, len(fields))
	result := decodedProfile{Strings: values}
	acknowledged := 0
	for name, value := range fields {
		switch name {
		case "display_name", "title", "pronouns", "real_name", "first_name", "last_name", "phone", "status_text", "status_emoji", "image_24", "image_32", "image_48", "image_72", "image_192", "image_512", "image_1024":
			var text string
			if err := json.Unmarshal(value, &text); err != nil {
				return decodedProfile{}, fmt.Errorf("profile field %s must be a string", name)
			}
			values[name] = text
		case "status_expiration":
			var expiration int64
			if err := json.Unmarshal(value, &expiration); err != nil || expiration < 0 {
				return decodedProfile{}, errors.New("profile field status_expiration must be a non-negative integer")
			}
			result.StatusExpiration = &expiration
		case "always_active", "is_custom_image":
			// Parsed for validation only: neither is settable through this API. They
			// used to be dropped from `values`, so `profile={"always_active":true}`
			// fell through to "must contain at least one supported field" and the
			// request was rejected as if the field were unknown.
			var boolean bool
			if err := json.Unmarshal(value, &boolean); err != nil {
				return decodedProfile{}, fmt.Errorf("profile field %s must be a boolean", name)
			}
			acknowledged++
		case "fields":
			// Custom profile field values, keyed by field id, each an object with a
			// value and an optional alt. An empty object clears nothing and simply
			// sets no field; an id whose definition does not accept the value is
			// refused by the service.
			var custom map[string]struct {
				Value string `json:"value"`
				Alt   string `json:"alt"`
			}
			if err := json.Unmarshal(value, &custom); err != nil {
				return decodedProfile{}, errors.New("profile field fields must be an object of field values")
			}
			result.HasFields = true
			for id, entry := range custom {
				result.Fields = append(result.Fields, domain.UserProfileFieldValue{FieldID: domain.ProfileFieldID(id), Value: entry.Value, Alt: entry.Alt})
			}
		default:
			return decodedProfile{}, fmt.Errorf("unsupported profile field %s", name)
		}
	}
	if len(values) == 0 && result.StatusExpiration == nil && acknowledged == 0 && !result.HasFields {
		return decodedProfile{}, errors.New("profile must contain at least one supported field")
	}
	return result, nil
}

// singleFieldProfile builds the same decodedProfile the profile object produces,
// from the name/value form. A standard field name sets that field; a name Slack's
// object also carries but this deployment does not store is refused rather than
// silently dropped; any other name is a custom profile field id, whose value the
// service validates against the workspace's definition.
func singleFieldProfile(name, value string) (decodedProfile, error) {
	result := decodedProfile{Strings: map[string]string{}}
	switch name {
	case "display_name", "title", "pronouns", "real_name", "first_name", "last_name", "phone", "status_text", "status_emoji", "image_24", "image_32", "image_48", "image_72", "image_192", "image_512", "image_1024":
		result.Strings[name] = value
	case "status_expiration":
		seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || seconds < 0 {
			return decodedProfile{}, errors.New("status_expiration must be a non-negative integer")
		}
		result.StatusExpiration = &seconds
	case "skype", "start_date", "email":
		// Standard Slack profile fields this deployment does not store. Refusing is
		// honest — accepting and dropping would report a change that did not happen.
		return decodedProfile{}, fmt.Errorf("profile field %s is not settable here", name)
	default:
		result.HasFields = true
		result.Fields = []domain.UserProfileFieldValue{{FieldID: domain.ProfileFieldID(name), Value: value}}
	}
	return result, nil
}

// decodeError carries the Slack error code the pinned contract declares for a
// request-decoding failure. Before this existed every caller either wrote the
// blanket `invalid_form_data` or — in eighteen places — returned without writing
// a body at all, which answered HTTP 200 with zero bytes and left an SDK unable
// to tell success from failure.
type decodeError struct {
	code   string
	detail string
}

func (e decodeError) Error() string { return e.detail }

func decodeFailure(code, detail string) error { return decodeError{code: code, detail: detail} }

// decodeErrorCode names a decode failure. `invalid_form_data` is the fallback
// because the pinned snapshot declares it for every operation that declares an
// error enum at all.
func decodeErrorCode(err error) string {
	var typed decodeError
	if errors.As(err, &typed) {
		return typed.code
	}
	var syntax *json.SyntaxError
	var unmarshal *json.UnmarshalTypeError
	if errors.As(err, &syntax) || errors.As(err, &unmarshal) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "invalid_json"
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return "request_timeout"
	}
	return "invalid_form_data"
}

// writeDecodeError is the single exit for a request that could not be decoded.
func writeDecodeError(w http.ResponseWriter, err error) {
	writeError(w, decodeErrorCode(err))
}

// requestCharset rejects a charset the decoder cannot honour. `invalid_charset`
// is declared by 87 of the 174 pinned operations and was never emitted.
func requestCharset(header string) error {
	for _, parameter := range strings.Split(header, ";")[1:] {
		name, value, found := strings.Cut(parameter, "=")
		if !found || strings.ToLower(strings.TrimSpace(name)) != "charset" {
			continue
		}
		switch strings.ToLower(strings.Trim(strings.TrimSpace(value), `"`)) {
		case "", "utf-8", "utf8", "us-ascii", "ascii":
		default:
			return decodeFailure("invalid_charset", "unsupported charset "+value)
		}
	}
	return nil
}

// decodeFields reads one request's arguments from the URL query and the body.
//
// The query is read for every encoding, and the body overrides it. Both the JSON
// and the multipart branches used to return before r.ParseForm ever ran, and
// r.MultipartForm.Value deliberately excludes the URL query, so those two
// encodings dropped every query-string argument: `POST /api/chat.postMessage
// ?channel=C1` with a JSON body carrying only `text` was answered `no_text`,
// naming an argument that was present because the one that was missing had been
// discarded. Splitting arguments between the query and the payload is legal and
// common — the pinned snapshot places `token` `in: query` for over a hundred
// operations and `in: formData` for files.upload and users.setPhoto — so the four
// encodings have to agree.
//
// The form branch reads r.PostForm rather than r.Form for the same reason: r.Form
// merges the query into the body, so the identical argument in both places was
// reported as a conflicting duplicate rather than resolved by the same precedence
// every other encoding uses.
func decodeFields(w http.ResponseWriter, r *http.Request) (map[string]string, error) {
	return decodeArguments(w, r, normalizeJSONField)
}

// decodeArguments is decodeFields with the JSON member decoding supplied by the
// caller, for the methods whose JSON arguments decode differently: api.test
// echoes whatever a JSON body carried, nested values included; the admin user
// group methods take `users` as an array; and the two setStatus methods
// (agents.sessions and assistant.threads) take a JSON null identity override
// as absent (identityOverrideJSONMember). Every other method refuses a
// non-scalar, or a null, in a scalar argument.
func decodeArguments(w http.ResponseWriter, r *http.Request, jsonMember func(name string, value json.RawMessage) (string, error)) (map[string]string, error) {
	fields := make(map[string]string)
	if err := collectFormValues(fields, r.URL.Query()); err != nil {
		return nil, err
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	header := r.Header.Get("Content-Type")
	if err := requestCharset(header); err != nil {
		return nil, err
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.SplitN(header, ";", 2)[0]))
	if contentType == "application/json" {
		body, err := decodeJSONFields(r.Body, jsonMember)
		if err != nil {
			// Every raw encoding/json failure is a malformed document; `invalid_json` is
			// the code the pinned enums declare for it. Returning the bare error left the
			// blanket `invalid_form_data` pointing the caller at the wrong encoding.
			var typed decodeError
			if errors.As(err, &typed) {
				return nil, err
			}
			return nil, decodeFailure("invalid_json", err.Error())
		}
		for name, value := range body {
			fields[name] = value
		}
		return fields, nil
	}
	if contentType == "multipart/form-data" {
		if err := r.ParseMultipartForm(maxRequestBody); err != nil {
			return nil, err
		}
		if r.MultipartForm == nil {
			return fields, nil
		}
		if err := collectFormValues(fields, r.MultipartForm.Value); err != nil {
			return nil, err
		}
		return fields, nil
	}
	// Go's parsePostForm treats an absent or unrecognised Content-Type as
	// application/octet-stream and reads nothing without reporting an error, so a
	// POST body would silently decode as no parameters at all. The pinned enums
	// reserve `missing_post_type` and `invalid_post_type` for exactly this. A
	// POST that carries no payload at all is legitimate (a bearer token in the
	// header is enough for many methods) and must not be rejected, so the check
	// only fires once a byte of body exists.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		body := bufio.NewReader(r.Body)
		r.Body = readCloser{Reader: body, Closer: r.Body}
		if _, err := body.Peek(1); err == nil {
			if contentType == "" {
				return nil, decodeFailure("missing_post_type", "a POST payload must declare a Content-Type")
			}
			if contentType != "application/x-www-form-urlencoded" {
				return nil, decodeFailure("invalid_post_type", "unsupported Content-Type "+contentType)
			}
		}
	}
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	if err := collectFormValues(fields, r.PostForm); err != nil {
		return nil, err
	}
	return fields, nil
}

// readCloser rebuilds an io.ReadCloser after the body has been wrapped for a
// lookahead, so ParseForm still reads every byte and Close still reaches the
// original body.
type readCloser struct {
	io.Reader
	io.Closer
}

func decodeJSONFields(body io.Reader, jsonMember func(name string, value json.RawMessage) (string, error)) (map[string]string, error) {
	fields := make(map[string]string)
	err := decodeJSONObject(body, func(name string, value json.RawMessage) error {
		normalized, err := jsonMember(name, value)
		if err != nil {
			return err
		}
		fields[name] = normalized
		return nil
	})
	if err != nil {
		return nil, err
	}
	return fields, nil
}

// decodeJSONObject walks a JSON request body that must be one object, handing
// each member to field once. An empty body is an empty object. Duplicate
// names, a non-object document and trailing values are refused here, so every
// caller shares one definition of a well-formed JSON request.
func decodeJSONObject(body io.Reader, field func(name string, value json.RawMessage) error) error {
	decoder := json.NewDecoder(io.LimitReader(body, maxRequestBody))
	start, err := decoder.Token()
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	if delimiter, ok := start.(json.Delim); !ok || delimiter != '{' {
		return decodeFailure("json_not_object", "JSON request must be an object")
	}
	seen := make(map[string]struct{})
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		name, ok := key.(string)
		if !ok {
			return decodeFailure("invalid_json", "JSON object field name is invalid")
		}
		if _, exists := seen[name]; exists {
			return decodeFailure("invalid_json", "request contains duplicate JSON field")
		}
		seen[name] = struct{}{}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		if err := field(name, value); err != nil {
			return err
		}
	}
	end, err := decoder.Token()
	if err != nil {
		return err
	}
	if delimiter, ok := end.(json.Delim); !ok || delimiter != '}' {
		return decodeFailure("invalid_json", "JSON request object is invalid")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return decodeFailure("invalid_json", "request contains multiple JSON values")
		}
		return err
	}
	return nil
}

func collectFormValues(fields map[string]string, source map[string][]string) error {
	for name, values := range source {
		if len(values) == 0 {
			return decodeFailure("invalid_form_data", "form fields must occur once")
		}
		for _, value := range values[1:] {
			if value != values[0] {
				return decodeFailure("invalid_form_data", "form fields must not contain conflicting values")
			}
		}
		value, err := normalizeListFieldValue(name, values[0])
		if err != nil {
			return err
		}
		fields[name] = value
	}
	return nil
}

func normalizeJSONScalar(value json.RawMessage) (string, error) {
	// A JSON null is not a value. json.Unmarshal writes nothing into a string for
	// it and reports no error, so `{"error":null}` used to decode to the empty
	// string and read as "the argument was not sent" — which silently discards an
	// argument /workflows.stepFailed declares required, and answers ok:true on
	// api.test for a request that named an error.
	if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		return "", decodeFailure("invalid_arg_name", "a JSON null is not an argument value")
	}
	var text string
	if err := json.Unmarshal(value, &text); err == nil {
		return text, nil
	}
	var scalar any
	if err := json.Unmarshal(value, &scalar); err != nil {
		return "", decodeFailure("invalid_arg_name", "request fields must be scalar values")
	}
	switch scalar := scalar.(type) {
	case bool:
		return strconv.FormatBool(scalar), nil
	case float64:
		return strconv.FormatFloat(scalar, 'f', -1, 64), nil
	case []any:
		// 83 of the 99 pinned enums declare invalid_array_arg for precisely an
		// array supplied where a scalar argument belongs.
		return "", decodeFailure("invalid_array_arg", "request field must not be an array")
	default:
		return "", decodeFailure("invalid_arg_name", "request fields must be scalar values")
	}
}

// isStructuredField names the arguments whose JSON value is forwarded verbatim
// rather than flattened to a scalar. This used to be two hand-maintained lists,
// one negated and one positive, differing only by "profile" — so adding a name to
// one and not the other silently changed how a value decoded.
//
// `error` is absent because it has no single shape. Exactly two operations in the
// pinned snapshot take an `error` argument: /api.test declares it `type: string`,
// and /workflows.stepFailed declares it `type: string`, `required: true`, with a
// description that reads "A JSON-based object with a `message` property". So the
// same argument name carries a bare string on one operation and a JSON object on
// the other, and the name alone cannot decide. Treating it as structured JSON
// made `{"error":"my_error"}` echo back the quoted `"\"my_error\""` while the
// equivalent form-encoded request echoed `my_error`; flattening it always broke
// workflows.stepFailed for every official SDK. It is decided by the value's own
// shape instead — see normalizeJSONField.
//
// The set is held against its sources by TestStructuredFieldsCoverEveryJSONArgument:
// every argument the pinned snapshot describes as JSON-bearing, and every
// argument an official SDK sends as a JSON array or object in a JSON body. It
// once omitted `prompts` and `loading_messages`, which python-slack-sdk sends
// as arrays for assistant.threads.setSuggestedPrompts and setStatus, so both
// methods answered invalid_array_arg to the SDK's own request.
func isStructuredField(name string) bool {
	switch name {
	case "primary_provider", "blocks", "attachments", "chunks", "files", "unfurls", "metadata", "message", "user_auth_blocks", "view", "outputs", "inputs", "dialog", "prefs", "document_content", "changes", "criteria", "description_blocks", "schema", "initial_fields", "cells", "comments", "comment", "item", "items", "expression_attributes", "expression_values", "prompts", "loading_messages", "property", "recurrence", "code_channel", "agent_resource", "csp", "commands":
		return true
	default:
		return false
	}
}

func normalizeJSONField(name string, value json.RawMessage) (string, error) {
	switch {
	case isListField(name):
		return normalizeJSONListField(value)
	case (isStructuredField(name) || name == "profile") && jsonIsString(value):
		// A structured argument may arrive as the JSON-encoded string the
		// form encoding carries — python-slack-sdk sends `blocks="[...]"` as
		// exactly that inside a JSON body, and Slack accepts it. The string is
		// that encoded document, so it is flattened exactly as its
		// form-encoded twin is; forwarding it verbatim handed the handler a
		// quoted string, and chat.postMessage answered no_text.
		return normalizeJSONScalar(value)
	case isStructuredField(name):
		var structured any
		if err := json.Unmarshal(value, &structured); err != nil || structured == nil {
			return "", decodeFailure("invalid_json", name+" must be structured JSON")
		}
	case name == "profile":
		var profile map[string]json.RawMessage
		if err := json.Unmarshal(value, &profile); err != nil || profile == nil {
			return "", decodeFailure("json_not_object", "profile must be a JSON object")
		}
	case name == "error" && jsonIsObject(value):
		// An object is forwarded verbatim, which is what workflows.stepFailed
		// needs; anything else is flattened, which keeps the form-encoded and
		// JSON-encoded forms of the scalar case identical.
	default:
		return normalizeJSONScalar(value)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, value); err != nil {
		return "", decodeFailure("invalid_json", "field is not valid JSON")
	}
	return compact.String(), nil
}

// jsonIsObject reports whether a raw JSON value is an object, the one shape that
// cannot survive being flattened into a form value and that a declared `error`
// argument may legitimately carry.
//
// It used to accept an array as well, so `{"error":[1]}` was forwarded verbatim
// and echoed back as the error code `[1]`. Both operations declare `error` as
// `type: string`, and 83 of the 99 pinned enums declare invalid_array_arg for
// exactly the case of an array where a scalar belongs.
func jsonIsObject(value json.RawMessage) bool {
	return jsonStartsWith(value, '{')
}

// jsonIsString reports whether a raw JSON value is a string.
func jsonIsString(value json.RawMessage) bool {
	return jsonStartsWith(value, '"')
}

func jsonStartsWith(value json.RawMessage, first byte) bool {
	for _, b := range value {
		switch b {
		case ' ', '\t', '\n', '\r':
			continue
		default:
			return b == first
		}
	}
	return false
}

func isListField(name string) bool {
	switch name {
	case "skill_ids", "creator_ids", "usergroup_ids", "channel_ids", "leaving_team_ids", "target_team_ids", "team_ids", "user_ids", "ids", "file_ids":
		return true
	default:
		return false
	}
}

func normalizeListFieldValue(name string, value string) (string, error) {
	if !isListField(name) {
		return value, nil
	}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || (trimmed[0] != '[' && trimmed[0] != '"') {
		return value, nil
	}
	return normalizeJSONListField(json.RawMessage(trimmed))
}

func normalizeJSONListField(value json.RawMessage) (string, error) {
	if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
		return "", decodeFailure("invalid_array_arg", "list fields must be strings or arrays of strings")
	}
	var values []string
	if err := json.Unmarshal(value, &values); err == nil {
		for index, item := range values {
			values[index] = strings.TrimSpace(item)
			if values[index] == "" {
				return "", decodeFailure("invalid_array_arg", "list fields must contain non-empty strings")
			}
		}
		return strings.Join(values, ","), nil
	}
	var scalar string
	if err := json.Unmarshal(value, &scalar); err != nil {
		return "", decodeFailure("invalid_array_arg", "list fields must be strings or arrays of strings")
	}
	return scalar, nil
}

// parseIDList reads a comma-separated list or a JSON array of strings into a
// typed ID slice. It replaces five near-identical splitters, only two of which
// understood the JSON-array form — which is why slackLists.access.set accepted
// `channel_ids=["C1"]` while canvases.access.set silently produced one bogus id.
func parseIDList[T ~string](raw string) []T {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "[") {
		var values []string
		if err := json.Unmarshal([]byte(trimmed), &values); err != nil {
			return nil
		}
		result := make([]T, 0, len(values))
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" {
				result = append(result, T(value))
			}
		}
		return result
	}
	parts := strings.Split(raw, ",")
	result := make([]T, 0, len(parts))
	for _, part := range parts {
		if value := strings.TrimSpace(part); value != "" {
			result = append(result, T(value))
		}
	}
	return result
}

func slackTimestamp(value time.Time) string {
	return fmt.Sprintf("%d.%06d", value.Unix(), value.Nanosecond()/1000)
}

// missingScopeError carries the scope the operation requires and the scopes the
// token actually holds. The pinned `default` response schema declares `needed`
// and `provided` next to `error` precisely so a client can repair the grant, so
// dropping them would leave `missing_scope` unactionable.
//
// `needed` lists every scope the operation would accept, any one of which
// suffices — Slack's own answer for conversations.history without a history
// scope names all four — and a single scope when there is only one.
type missingScopeError struct {
	needed   []auth.Scope
	provided []string
}

func (e missingScopeError) Error() string {
	return fmt.Sprintf("missing scope %s", e.neededValue())
}

func (e missingScopeError) neededValue() string {
	values := make([]string, 0, len(e.needed))
	for _, scope := range e.needed {
		values = append(values, string(scope))
	}
	return strings.Join(values, ",")
}

// requireAnyScope refuses a principal that holds none of scopes, any one of
// which the operation accepts, and records them as the method's accepted
// scopes for X-Accepted-OAuth-Scopes. Empty names are ignored; with none left
// the operation needs nothing beyond authentication.
func requireAnyScope(r *http.Request, principal auth.Principal, scopes ...auth.Scope) error {
	accepted := make([]auth.Scope, 0, len(scopes))
	for _, scope := range scopes {
		if scope != "" {
			accepted = append(accepted, scope)
		}
	}
	recordAcceptedScopes(r, accepted...)
	if len(accepted) == 0 || principalHasAnyScope(principal, accepted...) {
		return nil
	}
	return missingScopeError{needed: accepted, provided: permissionScopes(principal)}
}

func (e missingScopeError) Unwrap() error { return auth.ErrMissingScope }

// accessLogLimits mirror the durable column bounds enforced by
// service.Messages.RecordAccess. A client controls both values through request
// headers, so the handler truncates rather than letting a long header turn an
// authenticated read into a dependency failure.
const (
	maxAccessLogIP        = 128
	maxAccessLogUserAgent = 1024
)

func truncate(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}

func (h Handler) authenticate(r *http.Request, scope auth.Scope) (auth.Principal, error) {
	principal, err := h.Authenticator.Authenticate(r)
	if err != nil {
		return auth.Principal{}, err
	}
	recordGrantedScopes(r, principal)
	if auth.IsControlPlaneScope(scope) && isBotPrincipal(principal) {
		return auth.Principal{}, errAdminScopeNeedsUserToken
	}
	if err := requireAnyScope(r, principal, scope); err != nil {
		return auth.Principal{}, err
	}
	if err := h.Messages.RecordAccess(r.Context(), principal.WorkspaceID, principal.UserID, truncate(r.RemoteAddr, maxAccessLogIP), truncate(r.UserAgent(), maxAccessLogUserAgent)); err != nil {
		return auth.Principal{}, fmt.Errorf("%w: %v", errAccessLogging, err)
	}
	return principal, nil
}

func (h Handler) authenticateApp(r *http.Request, scope auth.Scope) (auth.Principal, error) {
	if h.appAuthenticator == nil {
		return auth.Principal{}, auth.ErrInvalidToken
	}
	principal, err := h.appAuthenticator.Authenticate(r)
	if err != nil {
		return auth.Principal{}, err
	}
	if principal.AppID == "" {
		return auth.Principal{}, auth.ErrInvalidToken
	}
	recordGrantedScopes(r, principal)
	if err := requireAnyScope(r, principal, scope); err != nil {
		return auth.Principal{}, err
	}
	return principal, nil
}

func writeAuthError(w http.ResponseWriter, err error) {
	if errors.Is(err, errAccessLogging) {
		writeError(w, "fatal_error")
		return
	}
	// A credential store that did not answer is server trouble, not an
	// authentication outcome. Answering `invalid_auth` here made official
	// clients discard their token and re-authenticate during every store
	// outage; `fatal_error` is the vocabulary's server-side failure and tells
	// them to retry with the credential they already hold.
	if errors.Is(err, auth.ErrCredentialStoreUnavailable) {
		writeError(w, "fatal_error")
		return
	}
	if errors.Is(err, errAdminScopeNeedsUserToken) {
		writeError(w, "not_allowed_token_type")
		return
	}
	var missing missingScopeError
	if errors.As(err, &missing) {
		body := map[string]any{"ok": false, "error": "missing_scope", "needed": missing.neededValue()}
		body["provided"] = strings.Join(missing.provided, ",")
		writeJSON(w, http.StatusOK, body)
		return
	}
	// Authentication outcomes are distinct members of Slack's error vocabulary:
	// `not_authed` (87 operations), `invalid_auth` (88),
	// `token_revoked` (52), `token_expired`, and `account_inactive` (86) — so collapsing them onto
	// `not_authed` told a client holding a stale or withdrawn token that it had
	// sent no credential at all. The specific sentinels are tested before the
	// class they wrap.
	//
	// Caveat recorded rather than hidden: the snapshot's enums are per-operation
	// and `token_revoked` is absent from 122 of them, so a revoked token on such
	// an operation now answers a code that operation does not enumerate. The
	// snapshot is demonstrably incomplete here (`account_inactive` and
	// `invalid_auth` appear on operations that omit `token_revoked` even though
	// all three describe the same credential check), and naming the real cause is
	// worth more to a caller than a code that is in the enum but wrong.
	switch {
	case errors.Is(err, auth.ErrTokenRevoked):
		writeError(w, "token_revoked")
	case errors.Is(err, auth.ErrTokenExpired):
		writeError(w, "token_expired")
	case errors.Is(err, auth.ErrAccountInactive):
		writeError(w, "account_inactive")
	case errors.Is(err, auth.ErrInvalidToken):
		writeError(w, "invalid_auth")
	default:
		writeError(w, "not_authed")
	}
}

// writeError answers a handled failure. Every Slack Web API failure is signalled
// with HTTP 200 and `{"ok":false,"error":…}`: the pinned contract declares only
// a `200` and a `default` response whose recorded examples are plain envelopes,
// and every official SDK keys its retry and rate-limit logic off the status
// code, so reporting a handled rejection as 4xx/5xx makes clients retry a
// request that can never succeed. AGENTS.md forbids the same thing from the
// other direction.
func writeError(w http.ResponseWriter, reason string) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": reason})
}

// writeJSON answers every one of this transport's routes.
//
// The charset is explicit because encoding/json emits UTF-8 and a client that
// guesses reads a multi-byte display name wrong. nosniff is here because nothing
// on this surface carried it: /api.test reflects a caller-supplied `error` value
// straight back into the body, so the whole surface was one Content-Type mistake
// away from a document rendered on this origin. It is one header on one helper,
// and it removes the class rather than the instance.
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (h Handler) createList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeListsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	includeCopied, err := parseBoolField(fields["include_copied_list_records"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	todoMode, err := parseBoolField(fields["todo_mode"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.CreateList(r.Context(), principal.WorkspaceID, principal.UserID, fields["name"], fields["description_blocks"], fields["schema"], domain.ListID(strings.TrimSpace(fields["copy_from_list_id"])), includeCopied, todoMode)
	if err != nil {
		writeError(w, mapServiceError(err, "list_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "list": listResponse(value)})
}

func (h Handler) updateList(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeListsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	todoMode, err := parseBoolField(fields["todo_mode"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.UpdateList(r.Context(), principal.WorkspaceID, principal.UserID, domain.ListID(strings.TrimSpace(fields["id"])), fields["name"], fields["description_blocks"], todoMode, strings.TrimSpace(fields["todo_mode"]) != "")
	if err != nil {
		writeError(w, mapServiceError(err, "list_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "list": listResponse(value)})
}

func (h Handler) createListItem(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeListsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["list_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	// duplicated_item_id copies an item of the list; it was ignored, so
	// duplicating an item made an empty one.
	value, err := h.Messages.CreateListItem(r.Context(), principal.WorkspaceID, principal.UserID, domain.ListID(strings.TrimSpace(fields["list_id"])), domain.ListItemID(strings.TrimSpace(fields["parent_item_id"])), fields["initial_fields"], domain.ListItemID(strings.TrimSpace(fields["duplicated_item_id"])))
	if err != nil {
		writeError(w, mapServiceError(err, "list_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "item": listItemResponse(value)})
}

func (h Handler) listItemInfo(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeListsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["list_id"]) == "" || strings.TrimSpace(fields["id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	includeSubscribed, err := parseBoolField(fields["include_is_subscribed"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.GetListItem(r.Context(), principal.WorkspaceID, principal.UserID, domain.ListID(strings.TrimSpace(fields["list_id"])), domain.ListItemID(strings.TrimSpace(fields["id"])))
	if err != nil {
		writeError(w, mapServiceError(err, "list_not_found"))
		return
	}
	item := listItemResponse(value)
	// include_is_subscribed asks whether the reader follows the row. Nothing
	// here lets a member follow a list row, so nobody does; it was dropped,
	// so the field a client asked for was missing rather than false.
	if includeSubscribed {
		item["is_subscribed"] = false
	}
	// Slack answers the row as `record`; `item` is kept for callers that
	// read this method before it said so.
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "item": item, "record": item})
}

func (h Handler) listItems(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeListsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["list_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	// slackLists.items.list used to be the one list decoder that skipped cursor
	// validation entirely (a tampered cursor reached the store and was reported as
	// list_not_found) and the one clamping `limit` to 1000 where every sibling
	// clamps to 200. It reads the shared decoder now, and pageRequest is gone.
	request, err := decodeListRequestFields(fields, "invalid_arg_name")
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	archived, err := parseBoolField(fields["archived"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	page, err := h.Messages.ListItems(r.Context(), principal.WorkspaceID, principal.UserID, domain.ListID(strings.TrimSpace(fields["list_id"])), request, archived)
	if err != nil {
		writeError(w, mapServiceError(err, "list_not_found"))
		return
	}
	items := make([]map[string]any, 0, len(page.Items))
	for _, value := range page.Items {
		items = append(items, listItemResponse(value))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items, "response_metadata": map[string]any{"next_cursor": page.NextCursor}, "has_more": page.HasMore})
}

func (h Handler) updateListItem(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeListsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["list_id"]) == "" || strings.TrimSpace(fields["cells"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	values, err := h.Messages.UpdateListCells(r.Context(), principal.WorkspaceID, principal.UserID, domain.ListID(strings.TrimSpace(fields["list_id"])), fields["cells"])
	if err != nil {
		writeError(w, mapServiceError(err, "list_not_found"))
		return
	}
	items := make([]map[string]any, 0, len(values))
	for _, value := range values {
		items = append(items, listItemResponse(value))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items})
}

func (h Handler) deleteListItem(w http.ResponseWriter, r *http.Request) {
	h.deleteListItemsWithScope(w, r, auth.ScopeListsWrite, false)
}

func (h Handler) deleteListItems(w http.ResponseWriter, r *http.Request) {
	h.deleteListItemsWithScope(w, r, auth.ScopeListsWrite, true)
}

func (h Handler) deleteListItemsWithScope(w http.ResponseWriter, r *http.Request, scope auth.Scope, multiple bool) {
	principal, err := h.authenticate(r, scope)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["list_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	// slackLists.items.delete takes one id and slackLists.items.deleteMultiple takes
	// a list. The single form used to be split on commas as well, so `id=R1,R2`
	// deleted two rows through the single-delete method, and the split of `id` was
	// pure waste on the deleteMultiple path.
	var ids []domain.ListItemID
	if multiple {
		ids = parseIDList[domain.ListItemID](fields["ids"])
	} else if id := strings.TrimSpace(fields["id"]); id != "" {
		if strings.Contains(id, ",") {
			writeError(w, "invalid_arg_name")
			return
		}
		ids = []domain.ListItemID{domain.ListItemID(id)}
	}
	if len(ids) == 0 {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.DeleteListItems(r.Context(), principal.WorkspaceID, principal.UserID, domain.ListID(strings.TrimSpace(fields["list_id"])), ids); err != nil {
		writeError(w, mapServiceError(err, "list_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) setListAccess(w http.ResponseWriter, r *http.Request) {
	h.changeListAccess(w, r, true)
}

func (h Handler) deleteListAccess(w http.ResponseWriter, r *http.Request) {
	h.changeListAccess(w, r, false)
}

func (h Handler) changeListAccess(w http.ResponseWriter, r *http.Request, set bool) {
	principal, err := h.authenticate(r, auth.ScopeListsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["list_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	channels := parseIDList[domain.ConversationID](fields["channel_ids"])
	users := parseIDList[domain.UserID](fields["user_ids"])
	if set {
		err = h.Messages.SetListAccess(r.Context(), principal.WorkspaceID, principal.UserID, domain.ListID(strings.TrimSpace(fields["list_id"])), domain.AccessLevel(strings.TrimSpace(fields["access_level"])), channels, users)
	} else {
		err = h.Messages.DeleteListAccess(r.Context(), principal.WorkspaceID, principal.UserID, domain.ListID(strings.TrimSpace(fields["list_id"])), channels, users)
	}
	if err != nil {
		writeError(w, mapServiceError(err, "list_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) startListDownload(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeListsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["list_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	includeArchived, err := parseBoolField(fields["include_archived"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.StartListDownload(r.Context(), principal.WorkspaceID, principal.UserID, domain.ListID(strings.TrimSpace(fields["list_id"])), includeArchived)
	if err != nil {
		writeError(w, mapServiceError(err, "list_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job_id": value.ID})
}

// downloadWorkflowStepResponsesCSV serves what
// functions.workflows.steps.responses.export acknowledges. Slack mails the
// report; this deployment serves it to anybody who could have asked for it,
// which is the workflow's managers and nobody else.
func (h Handler) downloadWorkflowStepResponsesCSV(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeWorkflowStepsExecute)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	workflowID := domain.WorkflowID(strings.TrimSpace(r.URL.Query().Get("workflow_id")))
	stepID := strings.TrimSpace(r.URL.Query().Get("step_id"))
	if workflowID == "" || stepID == "" {
		writeError(w, "invalid_arguments")
		return
	}
	responses, err := h.Messages.WorkflowStepResponses(r.Context(), principal.WorkspaceID, principal.UserID, workflowID, stepID)
	if err != nil {
		writeError(w, mapServiceError(err, "workflow_not_found"))
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "attachment; filename="+strconv.Quote(string(workflowID)+"-"+stepID+".csv"))
	writer := csv.NewWriter(w)
	if err := writer.Write([]string{"run_id", "step_id", "user_id", "status", "outputs", "completed_at"}); err != nil {
		return
	}
	for _, response := range responses {
		completed := ""
		if !response.CompletedAt.IsZero() {
			completed = response.CompletedAt.UTC().Format(time.RFC3339)
		}
		if err := writer.Write([]string{
			string(response.RunID), string(response.StepID), string(response.ActorID),
			string(response.Status), response.Outputs, completed,
		}); err != nil {
			return
		}
	}
	writer.Flush()
}

func (h Handler) downloadListCSV(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeListsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	listID := domain.ListID(strings.TrimSpace(r.URL.Query().Get("list_id")))
	jobID := domain.ListDownloadID(strings.TrimSpace(r.URL.Query().Get("job_id")))
	if listID == "" || jobID == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	download, err := h.Messages.GetListDownload(r.Context(), principal.WorkspaceID, principal.UserID, jobID)
	if err != nil || download.ListID != listID {
		if err == nil {
			err = store.ErrNotFound
		}
		writeError(w, mapServiceError(err, "list_not_found"))
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Quoted, because an unquoted filename parameter ends at the first space or
	// separator: an id carrying one truncated the header a receiving client read.
	w.Header().Set("Content-Disposition", "attachment; filename="+strconv.Quote(string(listID)+".csv"))
	writer := csv.NewWriter(w)
	if err := writer.Write([]string{"item_id", "fields"}); err != nil {
		return
	}
	cursor := domain.Cursor("")
	for {
		page, err := h.Messages.ListItems(r.Context(), principal.WorkspaceID, principal.UserID, listID, domain.PageRequest{Limit: 100, Cursor: cursor}, download.IncludeArchived)
		if err != nil {
			return
		}
		for _, item := range page.Items {
			if err := writer.Write([]string{string(item.ID), item.Fields}); err != nil {
				return
			}
		}
		writer.Flush()
		// A cursor that does not advance ends the export. Without it a store
		// that repeated a page would stream the same rows until the client
		// gave up, and a CSV that never ends looks like a slow one.
		if err := writer.Error(); err != nil || !page.HasMore || page.NextCursor == "" || page.NextCursor == cursor {
			return
		}
		cursor = page.NextCursor
	}
}

func (h Handler) getListDownload(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeListsRead)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["list_id"]) == "" || strings.TrimSpace(fields["job_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	value, err := h.Messages.GetListDownload(r.Context(), principal.WorkspaceID, principal.UserID, domain.ListDownloadID(strings.TrimSpace(fields["job_id"])))
	if err != nil || value.ListID != domain.ListID(strings.TrimSpace(fields["list_id"])) {
		if err == nil {
			err = store.ErrNotFound
		}
		writeError(w, mapServiceError(err, "list_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": value.Status, "download_url": value.URL})
}

func listResponse(value domain.List) map[string]any {
	return map[string]any{"id": value.ID, "name": value.Name, "description_blocks": json.RawMessage(value.DescriptionBlocks), "schema": json.RawMessage(value.Schema), "todo_mode": value.TodoMode, "date_created": value.CreatedAt.Unix()}
}

func listItemResponse(value domain.ListItem) map[string]any {
	return map[string]any{"id": value.ID, "list_id": value.ListID, "fields": json.RawMessage(value.Fields), "date_created": value.CreatedAt.Unix(), "created_by": value.CreatedBy, "updated_by": value.UpdatedBy, "archived": value.Archived}
}

// clampLimit normalizes a wire `limit`. Slack clamps a limit above a method's
// documented maximum instead of rejecting it, and reads 0 as "the default" —
// python-slack-sdk and Bolt send limit=0 when a caller leaves it unset — so
// only a value that is not a non-negative integer is an error. This replaces twelve separate limit parsers with
// five different ceilings, one of which (pageRequest) returned a nil error for an
// out-of-range value and handed Limit: 0 to the store — the store then answered
// with a bare errors.New that reached the client as a 503.
//
// The pinned snapshot declares no universal code for a rejected argument *value*;
// `invalid_arg_name` is the closest code it declares for every operation that
// declares an enum at all, so it is used here.
func clampLimit(raw string, fallback, maximum int) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return 0, decodeFailure("invalid_arg_name", "limit must be a non-negative integer")
	}
	if value == 0 {
		return fallback, nil
	}
	if value > maximum {
		return maximum, nil
	}
	return value, nil
}

// maxPageNumber bounds a wire `page`. It exists so the offset a page describes
// cannot overflow the arithmetic that computes it, here or in the services that
// take a page number directly; it is far past any collection this system can
// hold, so no caller reaches it by paginating.
const maxPageNumber = 1_000_000

// pageNumber reads a wire `page`, which is an offset and not a limit.
//
// It is deliberately not clampLimit. Clamping silently answered `"ok":true` with
// page 100's files under `"page":100` for every page above the ceiling, so a
// caller paginating a collection of 20,000 files at count=1 — a collection this
// same response described as 20,000 pages — was served the same page forever with
// nothing on the wire saying so. A limit above a maximum has an obvious best
// answer and Slack clamps it; an offset does not, so an unusable one is refused
// with the `invalid_arg_name` these operations declare for a rejected argument.
func pageNumber(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 1, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 || value > maxPageNumber {
		return 0, decodeFailure("invalid_arg_name", "page must be a positive integer no greater than "+strconv.Itoa(maxPageNumber))
	}
	return value, nil
}

// reminderSchedule reads reminders.add's `time`: a Unix timestamp, a number of
// seconds from now (under a day), or one of the phrases Slack documents - "in
// 15 minutes", "tomorrow at 9am", "every Thursday", "every day at 9am" - read
// in the member's zone. Anything else is cannot_parse, as it was for every
// phrase before.
func reminderSchedule(raw string, now time.Time, location *time.Location, clock domain.ReminderClock) (domain.ReminderSchedule, error) {
	raw = strings.TrimSpace(raw)
	if _, err := strconv.ParseInt(raw, 10, 64); err != nil {
		occurrence, parseErr := domain.ParseReminderTimeAt(raw, now, location, clock)
		if parseErr != nil || !occurrence.Due.After(now) || occurrence.Due.After(now.AddDate(5, 0, 0)) {
			return domain.ReminderSchedule{}, decodeFailure("cannot_parse", "time is not a timestamp, a number of seconds, or a reminder phrase")
		}
		return domain.ReminderSchedule{Due: occurrence.Due, Recurrence: occurrence.Recurrence, TimeZone: location.String(), Anchor: occurrence.Anchor}, nil
	}
	due, err := reminderTime(raw, now)
	if err != nil {
		return domain.ReminderSchedule{}, err
	}
	return domain.ReminderSchedule{Due: due, TimeZone: location.String()}, nil
}

// reminderRecurrence reads reminders.add's recurrence object: a frequency of
// daily, weekly, monthly or yearly, and for weekly the weekdays it falls on,
// which are optional. Anything else is a recurrence the method
// cannot read, which its pinned errors call cannot_parse.
func reminderRecurrence(raw string) (domain.ReminderRecurrence, []time.Weekday, error) {
	var value struct {
		Frequency string   `json:"frequency"`
		Weekdays  []string `json:"weekdays"`
	}
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return "", nil, decodeFailure("cannot_parse", "recurrence must be an object with a frequency")
	}
	recurrence := domain.ReminderRecurrence(strings.ToLower(strings.TrimSpace(value.Frequency)))
	if recurrence == domain.ReminderOnce || !recurrence.Valid() {
		return "", nil, decodeFailure("cannot_parse", "recurrence.frequency must be daily, weekly, monthly or yearly")
	}
	if recurrence != domain.ReminderWeekly {
		if len(value.Weekdays) > 0 {
			return "", nil, decodeFailure("cannot_parse", "recurrence.weekdays belongs to a weekly frequency")
		}
		return recurrence, nil, nil
	}

	weekdays := make([]time.Weekday, 0, len(value.Weekdays))
	for _, name := range value.Weekdays {
		day, ok := domain.ParseReminderWeekday(name)
		if !ok {
			return "", nil, decodeFailure("cannot_parse", "recurrence.weekdays names a day that is not one")
		}
		weekdays = append(weekdays, day)
	}
	return recurrence, domain.NormalizeReminderWeekdays(weekdays), nil
}

func reminderTime(raw string, now time.Time) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return time.Time{}, decodeFailure("cannot_parse", "time must be a Unix timestamp or a number of seconds")
	}
	if seconds <= 0 {
		return time.Time{}, decodeFailure("cannot_parse", "time must be positive")
	}
	if seconds < secondsPerDay {
		return now.Add(time.Duration(seconds) * time.Second), nil
	}
	when := time.Unix(seconds, 0).UTC()
	if seconds > now.AddDate(5, 0, 0).Unix() {
		return time.Time{}, decodeFailure("cannot_parse", "time must be within five years")
	}
	return when, nil
}

const secondsPerDay = 24 * 60 * 60

func (h Handler) presentEntityDetails(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["trigger_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	userAuthRequired, err := parseBoolField(fields["user_auth_required"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	err = h.Messages.PresentEntityDetails(r.Context(), principal.WorkspaceID, principal.UserID, fields["trigger_id"], fields["metadata"], userAuthRequired, fields["user_auth_url"], fields["error"])
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_arguments"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) presentEntityComments(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["trigger_id"]) == "" || strings.TrimSpace(fields["comments"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	canPostComment, err := parseBoolField(fields["can_post_comment"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	userAuthRequired, err := parseBoolField(fields["user_auth_required"])
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	err = h.Messages.PresentEntityComments(r.Context(), principal.WorkspaceID, principal.UserID, fields["trigger_id"], fields["comments"], fields["cursor"], canPostComment, fields["delete_action_id"], userAuthRequired, fields["user_auth_url"], fields["error"])
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_arguments"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) acknowledgeEntityCommentAction(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, "")
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if strings.TrimSpace(fields["trigger_id"]) == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	err = h.Messages.AcknowledgeEntityCommentAction(r.Context(), principal.WorkspaceID, principal.UserID, fields["trigger_id"], fields["comment"], fields["error"])
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_arguments"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// queryCredentialNames are the parameters that must never be read from a URL
// query on the OpenID Connect endpoints. A query string is retained by access
// logs, proxy logs, browser history and the Referer header of any subsequent
// navigation, so a credential placed there is disclosed for as long as those
// records live.
//
// oauth.access and oauth.v2.access are deliberately excluded: the pinned contract
// declares `client_secret` and `code` as `in: query` parameters of both
// (specs/upstream/slack-api-specs/web-api/slack_web_openapi_v2.json), so
// rejecting them there would break the documented contract. The openid.connect.*
// endpoints are absent from that snapshot and are governed by RFC 6749 / RFC 6750
// instead.
var queryCredentialNames = []string{"client_secret", "code", "code_verifier", "refresh_token", "token"}

func queryCarriesCredential(r *http.Request) bool {
	query := r.URL.Query()
	for _, name := range queryCredentialNames {
		if _, present := query[name]; present {
			return true
		}
	}
	return false
}

func (h Handler) openIDConnectToken(w http.ResponseWriter, r *http.Request) {
	// openid.connect.token is not in the pinned Slack snapshot, so RFC 6749 §3.2 is
	// the governing contract: "The client MUST use the HTTP POST method when making
	// access token requests." A GET carried the client secret, the authorization
	// code and the PKCE verifier in the URL, where they reach access logs, proxy
	// logs and the Referer header of any subsequent navigation.
	if r.Method != http.MethodPost {
		writeError(w, "invalid_request")
		return
	}
	// Requiring POST is not enough on its own: ParseForm merges the URL query into
	// r.Form, so a POST could still carry the secret, the code or the PKCE verifier
	// in the query string and have it honoured.
	if queryCarriesCredential(r) {
		writeError(w, "invalid_request")
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	clientID, clientSecret := strings.TrimSpace(fields["client_id"]), strings.TrimSpace(fields["client_secret"])
	if basicID, basicSecret, ok := r.BasicAuth(); ok {
		if clientID != "" && clientID != basicID || clientSecret != "" && clientSecret != basicSecret {
			writeError(w, "invalid_client")
			return
		}
		if clientID == "" {
			clientID = basicID
		}
		if clientSecret == "" {
			clientSecret = basicSecret
		}
	}
	token, err := h.Messages.OpenIDConnectToken(r.Context(), clientID, clientSecret, fields["code"], fields["redirect_uri"], fields["grant_type"], fields["refresh_token"], fields["code_verifier"])
	if err != nil {
		reason := "invalid_grant"
		if errors.Is(err, domain.ErrInvalidOAuthClient) {
			reason = "invalid_client"
		} else if strings.TrimSpace(fields["grant_type"]) != "" && strings.TrimSpace(fields["grant_type"]) != "authorization_code" && strings.TrimSpace(fields["grant_type"]) != "refresh_token" {
			reason = "unsupported_grant_type"
		}
		writeError(w, reason)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "access_token": token.AccessToken, "token_type": token.TokenType, "id_token": token.IDToken, "refresh_token": token.RefreshToken})
}

func (h Handler) openIDConnectUserInfo(w http.ResponseWriter, r *http.Request) {
	// OpenID Connect Core §5.3.1 requires the UserInfo request to present its
	// access token as a bearer credential, and RFC 6750 §2.3 warns that the URI
	// query form "SHOULD NOT be used" because the URL is recorded by every proxy,
	// access log and browser history along the way. GET stays registered — §5.3.1
	// requires it — but the credential has to arrive in the header or the body.
	if queryCarriesCredential(r) {
		writeError(w, "invalid_request")
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	token := headerToken(r)
	if token == "" {
		token = strings.TrimSpace(fields["token"])
	}
	if token == "" {
		writeError(w, "invalid_auth")
		return
	}
	value, err := h.Messages.OpenIDConnectUserInfo(r.Context(), token)
	if err != nil {
		writeError(w, "invalid_auth")
		return
	}
	response := value.Claims()
	response["ok"] = true
	writeJSON(w, http.StatusOK, response)
}

type incomingWebhookPayload struct {
	Text        string          `json:"text"`
	ThreadTS    string          `json:"thread_ts"`
	Blocks      json.RawMessage `json:"blocks"`
	Attachments json.RawMessage `json:"attachments"`
	UnfurlLinks *bool           `json:"unfurl_links"`
	UnfurlMedia *bool           `json:"unfurl_media"`
}

// maxIncomingWebhookBody bounds what an incoming webhook reads, in either
// encoding.
const maxIncomingWebhookBody = 1 << 20

// incomingWebhookBody returns the JSON message an incoming webhook POST
// carries. Slack accepts it as the request body or, as older integrations and
// `curl --data-urlencode` send it, as the `payload` field of a form-encoded
// body; the second used to be refused as invalid_payload.
func incomingWebhookBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxIncomingWebhookBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxIncomingWebhookBody {
		return nil, errors.New("incoming webhook body is too large")
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/x-www-form-urlencoded" && !bytes.HasPrefix(bytes.TrimSpace(body), []byte("payload=")) {
		return body, nil
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, err
	}
	payload := values.Get("payload")
	if payload == "" {
		return nil, errors.New("form-encoded incoming webhook has no payload field")
	}
	return []byte(payload), nil
}

func (h Handler) incomingWebhook(w http.ResponseWriter, r *http.Request) {
	workspaceID := domain.WorkspaceID(r.PathValue("workspace"))
	appID := domain.AppID(r.PathValue("app"))
	secret := r.PathValue("secret")
	var payload incomingWebhookPayload
	raw, err := incomingWebhookBody(r)
	if err != nil || json.Unmarshal(raw, &payload) != nil || (payload.Text == "" && len(payload.Blocks) == 0 && len(payload.Attachments) == 0) || (len(payload.Blocks) > 0 && !json.Valid(payload.Blocks)) || (len(payload.Attachments) > 0 && !json.Valid(payload.Attachments)) {
		writeIncomingWebhookError(w, http.StatusBadRequest, "invalid_payload")
		return
	}
	blocks, err := domain.NormalizeBlocks(payload.Blocks)
	if err != nil {
		writeIncomingWebhookError(w, http.StatusBadRequest, "invalid_blocks")
		return
	}
	attachments, err := domain.NormalizeAttachments(payload.Attachments)
	if err != nil {
		writeIncomingWebhookError(w, http.StatusBadRequest, "invalid_payload")
		return
	}
	// Slack's incoming-webhook response body is the literal string "ok" and carries
	// no message, so the posted message is intentionally not part of the response.
	if _, err := h.Messages.PostIncomingWebhookWithAttachments(r.Context(), workspaceID, appID, secret, domain.IncomingWebhookPost{
		Text: payload.Text, Blocks: blocks, Attachments: attachments,
		ThreadTimestamp: domain.MessageTimestamp(payload.ThreadTS), IdempotencyKey: r.Header.Get("Idempotency-Key"),
		UnfurlLinks: payload.UnfurlLinks, UnfurlMedia: payload.UnfurlMedia,
	}); err != nil {
		// Incoming webhooks are not Web API methods: the pinned contract for
		// hooks.slack.com is a plain-text body with a non-200 status. An unknown
		// workspace, app, secret, or a disabled hook is indistinguishable to the
		// caller by design, so all of them answer 404 `no_team`.
		if errors.Is(err, domain.ErrConversationAlreadyArchived) {
			writeIncomingWebhookError(w, http.StatusGone, "channel_is_archived")
			return
		}
		if errors.Is(err, domain.ErrInvalidBlocks) {
			writeIncomingWebhookError(w, http.StatusBadRequest, "invalid_blocks")
			return
		}
		reason := mapServiceError(err, "no_team")
		status := http.StatusBadRequest
		if reason == "no_team" {
			status = http.StatusNotFound
		} else {
			reason = "invalid_payload"
		}
		writeIncomingWebhookError(w, status, reason)
		return
	}
	writePlain(w, http.StatusOK, "ok")
}

// workflowTriggerWebhook receives the external POST that fires a webhook
// trigger. Like an incoming webhook, the path secret is the whole credential:
// an unknown workspace, trigger, or secret, a disabled trigger, and an
// unpublished workflow all answer the same plain-text 404 `no_team`, and a
// successful fire answers the literal string "ok". The posted JSON object
// becomes the run's inputs.
func (h Handler) workflowTriggerWebhook(w http.ResponseWriter, r *http.Request) {
	workspaceID := domain.WorkspaceID(r.PathValue("workspace"))
	triggerID := domain.WorkflowTriggerID(r.PathValue("trigger"))
	secret := r.PathValue("secret")
	inputs := "{}"
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeIncomingWebhookError(w, http.StatusBadRequest, "invalid_payload")
		return
	}
	if trimmed := strings.TrimSpace(string(body)); trimmed != "" {
		var object map[string]json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &object); err != nil || object == nil {
			writeIncomingWebhookError(w, http.StatusBadRequest, "invalid_payload")
			return
		}
		inputs = trimmed
	}
	if _, err := h.Messages.RunWebhookTrigger(r.Context(), workspaceID, triggerID, secret, inputs); err != nil {
		if errors.Is(err, domain.ErrWebhookTriggerSecret) || errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
			writeIncomingWebhookError(w, http.StatusNotFound, "no_team")
			return
		}
		writeIncomingWebhookError(w, http.StatusBadRequest, "invalid_payload")
		return
	}
	writePlain(w, http.StatusOK, "ok")
}

// writeIncomingWebhookError is distinct from writePlain so the source-level
// Slack error-contract gate can identify the argument that is an error code.
// Incoming webhooks intentionally return plain text rather than a Web API JSON
// envelope.
func writeIncomingWebhookError(w http.ResponseWriter, status int, code string) {
	writePlain(w, status, code)
}

func writePlain(w http.ResponseWriter, status int, value string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, value)
}

func (h Handler) adminIncomingWebhookCreate(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminAppsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if fields["app_id"] == "" || fields["channel_id"] == "" || fields["bot_user_id"] == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	webhook, secret, err := h.Messages.AdminCreateIncomingWebhook(r.Context(), principal.WorkspaceID, principal.UserID, domain.AppID(fields["app_id"]), domain.ConversationID(fields["channel_id"]), domain.UserID(fields["bot_user_id"]))
	if err != nil {
		writeError(w, mapServiceError(err, "invalid_arguments"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "incoming_webhook": map[string]any{"id": webhook.ID, "channel_id": webhook.ConversationID, "url": originURL(h.origin(r), domain.IncomingWebhookPath(webhook.WorkspaceID, webhook.AppID, secret))}})
}

func (h Handler) adminIncomingWebhookEnable(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeAdminAppsWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeDecodeError(w, err)
		return
	}
	if fields["webhook_id"] == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	// This accepted only the literals "true"/"false", diverging from every other
	// boolean in this file, which also accept 1/0 and any casing.
	raw, present := fields["enabled"]
	if !present {
		writeError(w, "invalid_arg_name")
		return
	}
	enabled, err := parseBoolField(raw)
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	if err := h.Messages.AdminSetIncomingWebhookEnabled(r.Context(), principal.WorkspaceID, principal.UserID, domain.IncomingWebhookID(fields["webhook_id"]), enabled); err != nil {
		writeError(w, mapServiceError(err, "invalid_arguments"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h Handler) filesGetUploadURLExternal(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeFilesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	name := strings.TrimSpace(fields["filename"])
	if name == "" {
		writeError(w, "invalid_arg_name")
		return
	}
	size, err := strconv.ParseInt(strings.TrimSpace(fields["length"]), 10, 64)
	if err != nil || size <= 0 {
		writeError(w, "invalid_arg_name")
		return
	}
	// The v2 flow never states a media type unless the caller passes one;
	// Slack infers it from the name, as the classic upload does.
	mimeType := strings.TrimSpace(fields["mime_type"])
	if mimeType == "" {
		mimeType = domain.InferMIMEType(name)
	}
	// alt_txt describes the file for a reader who cannot see it, and
	// snippet_type uploads the bytes as a snippet in that syntax. Python
	// slack_sdk 3.45.0 and the Java client 1.52.0 send alt_txt; @slack/web-api
	// 8.2.0 sends the same value as alt_text. Both used to be dropped.
	description := fields["alt_txt"]
	if strings.TrimSpace(description) == "" {
		description = fields["alt_text"]
	}
	upload, err := h.Messages.CreateExternalUpload(r.Context(), principal.WorkspaceID, principal.UserID, domain.ExternalUploadRequest{
		Name: name, MIMEType: mimeType, Size: size, TTL: 15 * time.Minute,
		Description: description, FileType: fields["snippet_type"],
	})
	if errors.Is(err, domain.ErrInvalidExternalUpload) {
		writeError(w, "invalid_arg_name")
		return
	}
	if err != nil {
		writeError(w, mapServiceError(err, "team_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "upload_url": slackobject.FileURLs{Origin: h.origin(r)}.ExternalUpload(string(upload.ID)), "file_id": upload.ID})
}

func (h Handler) externalFileUpload(w http.ResponseWriter, r *http.Request) {
	id := domain.ExternalUploadID(strings.TrimSpace(r.PathValue("upload")))
	if id == "" || r.ContentLength < 0 {
		writeUploadFailure(w, http.StatusBadRequest, "invalid_arg_name")
		return
	}
	source := io.Reader(r.Body)
	size := r.ContentLength
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && mediaType == "multipart/form-data" {
		reader, err := r.MultipartReader()
		if err != nil {
			writeUploadFailure(w, http.StatusBadRequest, "invalid_arg_name")
			return
		}
		var bodyPart *multipart.Part
		for {
			part, partErr := reader.NextPart()
			if errors.Is(partErr, io.EOF) {
				break
			}
			if partErr != nil {
				writeUploadFailure(w, http.StatusBadRequest, "invalid_arg_name")
				return
			}
			if part.FormName() == "body" {
				bodyPart = part
				break
			}
			_ = part.Close()
		}
		if bodyPart == nil {
			writeUploadFailure(w, http.StatusBadRequest, "invalid_arg_name")
			return
		}
		defer bodyPart.Close()
		source = bodyPart
		// multipart.Part deliberately does not expose a length. The durable
		// upload ticket supplies it and the blob adapter enforces it exactly.
		size = -1
	}
	if err := h.Messages.UploadExternalFile(r.Context(), id, size, source); err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeUploadFailure(w, http.StatusNotFound, "file_not_found")
		case errors.Is(err, domain.ErrBlobUnavailable):
			writeUploadFailure(w, http.StatusServiceUnavailable, "file_storage_unavailable")
		case errors.Is(err, domain.ErrInvalidExternalUpload):
			writeUploadFailure(w, http.StatusBadRequest, "invalid_arg_name")
		default:
			writeUploadFailure(w, http.StatusInternalServerError, "fatal_error")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// writeUploadFailure answers the upload URL filesGetUploadURLExternal hands
// out. That URL is not a Web API method: Slack's answers it with a plain HTTP
// status, and the official SDKs judge the upload by that status alone —
// @slack/web-api and python slack_sdk both treat any 200 as success and go on
// to files.completeUploadExternal. A refusal written as 200 {"ok":false} was
// therefore reported to the caller as a successful upload.
func writeUploadFailure(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": reason})
}

func (h Handler) filesCompleteUploadExternal(w http.ResponseWriter, r *http.Request) {
	principal, err := h.authenticate(r, auth.ScopeFilesWrite)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	fields, err := decodeFields(w, r)
	if err != nil {
		writeError(w, "invalid_arg_name")
		return
	}
	completions := make([]domain.ExternalUploadCompletion, 0, 1)
	if uploadID := strings.TrimSpace(fields["upload_id"]); uploadID != "" {
		completions = append(completions, domain.ExternalUploadCompletion{ID: domain.ExternalUploadID(uploadID), Title: fields["title"]})
	} else {
		var entries []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		}
		raw := strings.TrimSpace(fields["files"])
		if raw == "" || json.Unmarshal([]byte(raw), &entries) != nil || len(entries) == 0 {
			writeError(w, "invalid_arg_name")
			return
		}
		for _, entry := range entries {
			completions = append(completions, domain.ExternalUploadCompletion{ID: domain.ExternalUploadID(strings.TrimSpace(entry.ID)), Title: strings.TrimSpace(entry.Title)})
		}
	}
	if len(completions) == 0 {
		writeError(w, "invalid_arg_name")
		return
	}
	if fields["title"] != "" && len(completions) == 1 {
		completions[0].Title = fields["title"]
	}
	channels := parseIDList[domain.ConversationID](fields["channels"])
	if channel := strings.TrimSpace(fields["channel_id"]); channel != "" {
		channels = append(channels, domain.ConversationID(channel))
	}
	files, err := h.Messages.CompleteExternalUploads(r.Context(), principal.WorkspaceID, principal.UserID, completions, channels, fields["initial_comment"], fields["blocks"], domain.MessageTimestamp(strings.TrimSpace(fields["thread_ts"])), false)
	if err != nil {
		if errors.Is(err, domain.ErrConversationAlreadyArchived) {
			// The current method reference does not enumerate chat.postMessage's
			// is_archived code. It names a channel that cannot accept the
			// resulting file-share message as posting_to_channel_denied.
			writeError(w, "posting_to_channel_denied")
			return
		}
		writeError(w, mapServiceError(err, "file_not_found"))
		return
	}
	responses := make([]map[string]any, 0, len(files))
	for _, file := range files {
		responses = append(responses, slackobject.File(h.origin(r), file))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "files": responses})
}

// resolvePostChannel reads chat.postMessage's `channel`, which Slack accepts
// as a conversation ID, a channel name with or without its `#`, or a user ID —
// the last meaning the direct conversation with that person, opened if it does
// not exist yet. Only the ID form used to work, so an app that posted to
// `#general` or DMed a user by ID was told channel_not_found.
func (h Handler) resolvePostChannel(ctx context.Context, principal auth.Principal, raw string) (domain.ConversationID, error) {
	raw = strings.TrimSpace(raw)
	switch {
	case raw == "":
		return "", decodeFailure("channel_not_found", "channel is required")
	case looksLikeUserID(raw):
		// The caller's own ID names their self-DM, which conversations.open
		// opens the same way.
		direct, err := h.Messages.OpenConversation(ctx, principal.WorkspaceID, principal.UserID, []domain.UserID{domain.UserID(raw)})
		if err != nil {
			return "", err
		}
		return direct.Conversation.ID, nil
	case strings.HasPrefix(raw, "#") || !looksLikeConversationID(raw):
		return h.conversationNamed(ctx, principal, strings.TrimPrefix(raw, "#"))
	default:
		return domain.ConversationID(raw), nil
	}
}

// conversationNamed finds the channel the caller can see by its exact name.
// It reads through the directory listing, so it can never resolve a private
// channel the caller could not list.
func (h Handler) conversationNamed(ctx context.Context, principal auth.Principal, name string) (domain.ConversationID, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", decodeFailure("channel_not_found", "channel is required")
	}
	request := domain.ConversationListRequest{Limit: 200, Query: name, Types: []domain.ConversationType{domain.ConversationTypePublic, domain.ConversationTypePrivate}}
	for {
		page, err := h.Messages.Conversations(ctx, principal.WorkspaceID, principal.UserID, request)
		if err != nil {
			return "", err
		}
		for _, conversation := range page.Conversations {
			if strings.EqualFold(conversation.Name, name) {
				return conversation.ID, nil
			}
		}
		if page.NextCursor == "" {
			return "", decodeFailure("channel_not_found", "no channel has that name")
		}
		request.Cursor = page.NextCursor
	}
}

// looksLikeUserID and looksLikeConversationID recognise identifier shapes: an
// uppercase kind letter followed by letters and digits. Slack's identifiers,
// and those domain.SlackID mints, are uppercase throughout; identifiers minted
// before SlackID carry a lowercase hex tail and stay valid. A channel name is
// lowercase from its first letter, so neither is confused with a name.
func looksLikeUserID(value string) bool {
	return len(value) > 1 && (value[0] == 'U' || value[0] == 'W') && slackIdentifierTail(value[1:])
}

func looksLikeConversationID(value string) bool {
	return len(value) > 1 && (value[0] == 'C' || value[0] == 'G' || value[0] == 'D') && slackIdentifierTail(value[1:])
}

func slackIdentifierTail(value string) bool {
	for index := 0; index < len(value); index++ {
		character := value[index]
		if (character < 'A' || character > 'Z') && (character < 'a' || character > 'z') && (character < '0' || character > '9') {
			return false
		}
	}
	return true
}
