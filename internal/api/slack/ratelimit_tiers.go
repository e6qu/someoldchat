package slack

// The Web API's per-method tiers. Keep each table sorted; the tests in
// ratelimit_test.go hold them to the compatibility ledger and to the pinned
// official Java SDK's published table.

// publishedMethodTiers is the tier the pinned official Java SDK's table
// (specs/upstream/java-slack-sdk/methods-rate-limits.json) publishes for each
// ledger method it lists. The four "hundreds of requests per minute" special
// tiers it names are tierHundreds; blocks.validate's is tierBlocksValidate.
var publishedMethodTiers = map[string]rateTier{
	"admin.analytics.getFile":                                  tier2,
	"admin.apps.activities.list":                               tier3,
	"admin.apps.approve":                                       tier2,
	"admin.apps.approved.list":                                 tier2,
	"admin.apps.clearResolution":                               tier2,
	"admin.apps.config.lookup":                                 tier2,
	"admin.apps.config.set":                                    tier3,
	"admin.apps.requests.cancel":                               tier2,
	"admin.apps.requests.list":                                 tier2,
	"admin.apps.restrict":                                      tier2,
	"admin.apps.restricted.list":                               tier2,
	"admin.apps.uninstall":                                     tier1,
	"admin.auth.policy.assignEntities":                         tier4,
	"admin.auth.policy.getEntities":                            tier4,
	"admin.auth.policy.removeEntities":                         tier4,
	"admin.barriers.create":                                    tier2,
	"admin.barriers.delete":                                    tier2,
	"admin.barriers.list":                                      tier2,
	"admin.barriers.update":                                    tier2,
	"admin.conversations.archive":                              tier2,
	"admin.conversations.bulkArchive":                          tier2,
	"admin.conversations.bulkDelete":                           tier2,
	"admin.conversations.bulkMove":                             tier2,
	"admin.conversations.convertToPrivate":                     tier2,
	"admin.conversations.convertToPublic":                      tier2,
	"admin.conversations.create":                               tier2,
	"admin.conversations.delete":                               tier2,
	"admin.conversations.disconnectShared":                     tier2,
	"admin.conversations.ekm.listOriginalConnectedChannelInfo": tier2,
	"admin.conversations.getConversationPrefs":                 tier2,
	"admin.conversations.getCustomRetention":                   tier2,
	"admin.conversations.getTeams":                             tier2,
	"admin.conversations.invite":                               tier2,
	"admin.conversations.lookup":                               tier2,
	"admin.conversations.removeCustomRetention":                tier2,
	"admin.conversations.rename":                               tier2,
	"admin.conversations.restrictAccess.addGroup":              tier2,
	"admin.conversations.restrictAccess.listGroups":            tier2,
	"admin.conversations.restrictAccess.removeGroup":           tier1,
	"admin.conversations.search":                               tier2,
	"admin.conversations.setConversationPrefs":                 tier2,
	"admin.conversations.setCustomRetention":                   tier2,
	"admin.conversations.setTeams":                             tier2,
	"admin.conversations.unarchive":                            tier2,
	"admin.emoji.add":                                          tier2,
	"admin.emoji.addAlias":                                     tier2,
	"admin.emoji.list":                                         tier2,
	"admin.emoji.remove":                                       tier2,
	"admin.emoji.rename":                                       tier2,
	"admin.functions.list":                                     tier2,
	"admin.functions.permissions.lookup":                       tier3,
	"admin.functions.permissions.set":                          tier3,
	"admin.inviteRequests.approve":                             tier2,
	"admin.inviteRequests.approved.list":                       tier2,
	"admin.inviteRequests.denied.list":                         tier2,
	"admin.inviteRequests.deny":                                tier2,
	"admin.inviteRequests.list":                                tier2,
	"admin.roles.addAssignments":                               tier2,
	"admin.roles.listAssignments":                              tier3,
	"admin.roles.removeAssignments":                            tier2,
	"admin.teams.admins.list":                                  tier3,
	"admin.teams.create":                                       tier1,
	"admin.teams.list":                                         tier3,
	"admin.teams.owners.list":                                  tier3,
	"admin.teams.settings.info":                                tier3,
	"admin.teams.settings.setDefaultChannels":                  tier2,
	"admin.teams.settings.setDescription":                      tier2,
	"admin.teams.settings.setDiscoverability":                  tier2,
	"admin.teams.settings.setIcon":                             tier2,
	"admin.teams.settings.setName":                             tier3,
	"admin.usergroups.addChannels":                             tier1,
	"admin.usergroups.addTeams":                                tier2,
	"admin.usergroups.listChannels":                            tier2,
	"admin.usergroups.removeChannels":                          tier2,
	"admin.users.assign":                                       tier2,
	"admin.users.getExpiration":                                tier4,
	"admin.users.invite":                                       tier2,
	"admin.users.list":                                         tier3,
	"admin.users.remove":                                       tier2,
	"admin.users.session.clearSettings":                        tier4,
	"admin.users.session.getSettings":                          tier4,
	"admin.users.session.invalidate":                           tier2,
	"admin.users.session.list":                                 tier2,
	"admin.users.session.reset":                                tier2,
	"admin.users.session.resetBulk":                            tier2,
	"admin.users.session.setSettings":                          tier4,
	"admin.users.setAdmin":                                     tier2,
	"admin.users.setExpiration":                                tier2,
	"admin.users.setOwner":                                     tier2,
	"admin.users.setRegular":                                   tier2,
	"admin.users.unsupportedVersions.export":                   tier1,
	"admin.workflows.collaborators.add":                        tier2,
	"admin.workflows.collaborators.remove":                     tier2,
	"admin.workflows.permissions.lookup":                       tier2,
	"admin.workflows.search":                                   tier2,
	"admin.workflows.unpublish":                                tier2,
	"agents.conversations.archive":                             tier2,
	"agents.conversations.create":                              tier2,
	"agents.conversations.getCanvas":                           tier3,
	"agents.conversations.listViews":                           tier3,
	"agents.conversations.removeView":                          tier3,
	"agents.conversations.setCanvasContent":                    tier3,
	"agents.conversations.setCommands":                         tier1,
	"agents.conversations.setProperties":                       tier3,
	"agents.conversations.setView":                             tier3,
	"agents.sessions.rename":                                   tier3,
	"agents.sessions.setStatus":                                tier3,
	"api.test":                                                 tier4,
	"apps.connections.open":                                    tier1,
	"apps.event.authorizations.list":                           tier4,
	"apps.manifest.create":                                     tier1,
	"apps.manifest.delete":                                     tier1,
	"apps.manifest.export":                                     tier3,
	"apps.manifest.update":                                     tier1,
	"apps.manifest.validate":                                   tier3,
	"apps.permissions.info":                                    tier2,
	"apps.permissions.request":                                 tier2,
	"apps.permissions.resources.list":                          tier2,
	"apps.permissions.scopes.list":                             tier2,
	"apps.permissions.users.list":                              tier2,
	"apps.permissions.users.request":                           tier2,
	"apps.uninstall":                                           tier1,
	"apps.user.connection.update":                              tier2,
	"assistant.threads.setStatus":                              tierHundreds,
	"assistant.threads.setSuggestedPrompts":                    tier3,
	"assistant.threads.setTitle":                               tier3,
	"auth.revoke":                                              tier3,
	"auth.teams.list":                                          tier2,
	"auth.test":                                                tierHundreds,
	"blocks.validate":                                          tierBlocksValidate,
	"bookmarks.add":                                            tier2,
	"bookmarks.edit":                                           tier2,
	"bookmarks.list":                                           tier3,
	"bookmarks.remove":                                         tier2,
	"bots.info":                                                tier3,
	"calls.add":                                                tier2,
	"calls.end":                                                tier2,
	"calls.info":                                               tier2,
	"calls.participants.add":                                   tier2,
	"calls.participants.remove":                                tier2,
	"calls.update":                                             tier2,
	"canvases.access.delete":                                   tier3,
	"canvases.access.set":                                      tier3,
	"canvases.create":                                          tier2,
	"canvases.delete":                                          tier3,
	"canvases.edit":                                            tier3,
	"canvases.sections.lookup":                                 tier3,
	"chat.appendStream":                                        tier4,
	"chat.delete":                                              tier3,
	"chat.deleteScheduledMessage":                              tier3,
	"chat.getPermalink":                                        tierHundreds,
	"chat.meMessage":                                           tier3,
	"chat.postEphemeral":                                       tier4,
	"chat.postMessage":                                         tierHundreds,
	"chat.scheduleMessage":                                     tier3,
	"chat.scheduledMessages.list":                              tier3,
	"chat.startStream":                                         tier2,
	"chat.stopStream":                                          tier2,
	"chat.unfurl":                                              tier3,
	"chat.update":                                              tier3,
	"conversations.acceptSharedInvite":                         tier1,
	"conversations.approveSharedInvite":                        tier1,
	"conversations.archive":                                    tier2,
	"conversations.canvases.create":                            tier2,
	"conversations.close":                                      tier2,
	"conversations.create":                                     tier2,
	"conversations.declineSharedInvite":                        tier1,
	"conversations.externalInvitePermissions.set":              tier2,
	"conversations.history":                                    tier3,
	"conversations.info":                                       tier3,
	"conversations.invite":                                     tier3,
	"conversations.inviteShared":                               tier2,
	"conversations.join":                                       tier3,
	"conversations.kick":                                       tier3,
	"conversations.leave":                                      tier3,
	"conversations.list":                                       tier2,
	"conversations.listConnectInvites":                         tier1,
	"conversations.mark":                                       tier3,
	"conversations.members":                                    tier4,
	"conversations.open":                                       tier3,
	"conversations.rename":                                     tier2,
	"conversations.replies":                                    tier3,
	"conversations.requestSharedInvite.approve":                tier2,
	"conversations.requestSharedInvite.deny":                   tier2,
	"conversations.requestSharedInvite.list":                   tier2,
	"conversations.setPurpose":                                 tier2,
	"conversations.setTopic":                                   tier2,
	"conversations.unarchive":                                  tier2,
	"dialog.open":                                              tier4,
	"dnd.endDnd":                                               tier2,
	"dnd.endSnooze":                                            tier2,
	"dnd.info":                                                 tier3,
	"dnd.setSnooze":                                            tier2,
	"dnd.teamInfo":                                             tier2,
	"emoji.list":                                               tier2,
	"files.comments.delete":                                    tier2,
	"files.completeUploadExternal":                             tier4,
	"files.delete":                                             tier3,
	"files.getUploadURLExternal":                               tier4,
	"files.info":                                               tier4,
	"files.list":                                               tier3,
	"files.remote.add":                                         tier2,
	"files.remote.info":                                        tier2,
	"files.remote.list":                                        tier2,
	"files.remote.remove":                                      tier2,
	"files.remote.share":                                       tier2,
	"files.remote.update":                                      tier2,
	"files.revokePublicURL":                                    tier3,
	"files.sharedPublicURL":                                    tier3,
	"files.upload":                                             tier2,
	"functions.completeError":                                  tier3,
	"functions.completeSuccess":                                tier3,
	"migration.exchange":                                       tier2,
	"oauth.access":                                             tier4,
	"oauth.token":                                              tier4,
	"oauth.v2.access":                                          tier4,
	"oauth.v2.exchange":                                        tier3,
	"openid.connect.token":                                     tier4,
	"openid.connect.userInfo":                                  tier3,
	"pins.add":                                                 tier2,
	"pins.list":                                                tier2,
	"pins.remove":                                              tier2,
	"reactions.add":                                            tier3,
	"reactions.get":                                            tier3,
	"reactions.list":                                           tier2,
	"reactions.remove":                                         tier2,
	"reminders.add":                                            tier2,
	"reminders.complete":                                       tier2,
	"reminders.delete":                                         tier2,
	"reminders.info":                                           tier2,
	"reminders.list":                                           tier2,
	"rtm.connect":                                              tier1,
	"rtm.start":                                                tier1,
	"search.all":                                               tier2,
	"search.files":                                             tier2,
	"search.messages":                                          tier2,
	"slackLists.access.delete":                                 tier3,
	"slackLists.access.set":                                    tier3,
	"slackLists.create":                                        tier2,
	"slackLists.download.get":                                  tier4,
	"slackLists.download.start":                                tier2,
	"slackLists.items.create":                                  tier3,
	"slackLists.items.delete":                                  tier2,
	"slackLists.items.deleteMultiple":                          tier2,
	"slackLists.items.info":                                    tier2,
	"slackLists.items.list":                                    tier2,
	"slackLists.items.update":                                  tier3,
	"slackLists.update":                                        tier2,
	"stars.add":                                                tier2,
	"stars.list":                                               tier3,
	"stars.remove":                                             tier2,
	"team.accessLogs":                                          tier2,
	"team.billableInfo":                                        tier2,
	"team.billing.info":                                        tier3,
	"team.externalTeams.disconnect":                            tier1,
	"team.externalTeams.list":                                  tier2,
	"team.info":                                                tier3,
	"team.integrationLogs":                                     tier2,
	"team.preferences.list":                                    tier3,
	"team.profile.get":                                         tier3,
	"tooling.tokens.rotate":                                    tier1,
	"usergroups.create":                                        tier2,
	"usergroups.disable":                                       tier2,
	"usergroups.enable":                                        tier2,
	"usergroups.list":                                          tier2,
	"usergroups.update":                                        tier2,
	"usergroups.users.list":                                    tier2,
	"usergroups.users.update":                                  tier2,
	"users.conversations":                                      tier2,
	"users.deletePhoto":                                        tier2,
	"users.discoverableContacts.lookup":                        tier2,
	"users.getPresence":                                        tier3,
	"users.identity":                                           tier3,
	"users.info":                                               tier4,
	"users.list":                                               tier2,
	"users.lookupByEmail":                                      tier3,
	"users.profile.get":                                        tier4,
	"users.profile.set":                                        tier3,
	"users.setActive":                                          tier2,
	"users.setPhoto":                                           tier2,
	"users.setPresence":                                        tier2,
	"views.open":                                               tier4,
	"views.publish":                                            tier4,
	"views.push":                                               tier4,
	"views.update":                                             tier4,
	"workflows.featured.add":                                   tier2,
	"workflows.featured.list":                                  tier2,
	"workflows.featured.remove":                                tier2,
	"workflows.featured.set":                                   tier2,
	"workflows.stepCompleted":                                  tier2,
	"workflows.stepFailed":                                     tier2,
	"workflows.updateStep":                                     tier2,
}

// referenceMethodTiers covers methods absent from the pinned SDK table.
// admin.analytics.messages.metadata and oauth.v2.user.access name special
// limits without numbers. They retain the default budget pending evidence.
var referenceMethodTiers = map[string]rateTier{
	"admin.analytics.channels.activity":                 tier2,               // https://docs.slack.dev/reference/methods/admin.analytics.channels.activity/
	"admin.analytics.channels.metadata":                 tier2,               // https://docs.slack.dev/reference/methods/admin.analytics.channels.metadata/
	"admin.analytics.members.activity":                  tier2,               // https://docs.slack.dev/reference/methods/admin.analytics.members.activity/
	"admin.analytics.members.metadata":                  tier2,               // https://docs.slack.dev/reference/methods/admin.analytics.members.metadata/
	"admin.analytics.messages.activity":                 tier2,               // https://docs.slack.dev/reference/methods/admin.analytics.messages.activity/
	"admin.analytics.messages.metadata":                 tier4,               // https://docs.slack.dev/reference/methods/admin.analytics.messages.metadata/
	"admin.analytics.slackbot.skills":                   tier3,               // https://docs.slack.dev/reference/methods/admin.analytics.slackbot.skills/
	"admin.analytics.slackbot.tools":                    tier3,               // https://docs.slack.dev/reference/methods/admin.analytics.slackbot.tools/
	"admin.apps.mcp.servers.list":                       tier3,               // https://docs.slack.dev/reference/methods/admin.apps.mcp.servers.list/
	"admin.apps.mcp.servers.permissions.list":           tier3,               // https://docs.slack.dev/reference/methods/admin.apps.mcp.servers.permissions.list/
	"admin.apps.mcp.servers.permissions.set":            tier3,               // https://docs.slack.dev/reference/methods/admin.apps.mcp.servers.permissions.set/
	"admin.apps.permissions.add":                        tier2,               // https://docs.slack.dev/reference/methods/admin.apps.permissions.add/
	"admin.apps.permissions.list":                       tier3,               // https://docs.slack.dev/reference/methods/admin.apps.permissions.list/
	"admin.apps.permissions.remove":                     tier2,               // https://docs.slack.dev/reference/methods/admin.apps.permissions.remove/
	"admin.apps.permissions.set":                        tier2,               // https://docs.slack.dev/reference/methods/admin.apps.permissions.set/
	"admin.audit.anomaly.allow.getItem":                 tier2,               // https://docs.slack.dev/reference/methods/admin.audit.anomaly.allow.getItem/
	"admin.audit.anomaly.allow.updateItem":              tier2,               // https://docs.slack.dev/reference/methods/admin.audit.anomaly.allow.updateItem/
	"admin.conversations.bulkSetExcludeFromSlackAi":     tier2,               // https://docs.slack.dev/reference/methods/admin.conversations.bulkSetExcludeFromSlackAi/
	"admin.conversations.bulkSetProperties":             tier2,               // https://docs.slack.dev/reference/methods/admin.conversations.bulkSetProperties/
	"admin.conversations.createForObjects":              tier2,               // https://docs.slack.dev/reference/methods/admin.conversations.createForObjects/
	"admin.conversations.kick":                          tier2,               // https://docs.slack.dev/reference/methods/admin.conversations.kick/
	"admin.conversations.linkObjects":                   tier2,               // https://docs.slack.dev/reference/methods/admin.conversations.linkObjects/
	"admin.conversations.unlinkObjects":                 tier2,               // https://docs.slack.dev/reference/methods/admin.conversations.unlinkObjects/
	"admin.slackbot.skills.list":                        tier2,               // https://docs.slack.dev/reference/methods/admin.slackbot.skills.list/
	"admin.slackbot.skills.publish":                     tier2,               // https://docs.slack.dev/reference/methods/admin.slackbot.skills.publish/
	"admin.slackbot.skills.setAutoEnabled":              tier2,               // https://docs.slack.dev/reference/methods/admin.slackbot.skills.setAutoEnabled/
	"admin.slackbot.skills.unpublish":                   tier2,               // https://docs.slack.dev/reference/methods/admin.slackbot.skills.unpublish/
	"admin.usergroups.addUsers":                         tier2,               // https://docs.slack.dev/reference/methods/admin.usergroups.addUsers/
	"admin.usergroups.create":                           tier1,               // https://docs.slack.dev/reference/methods/admin.usergroups.create/
	"admin.usergroups.fetch":                            tier1,               // https://docs.slack.dev/reference/methods/admin.usergroups.fetch/
	"admin.usergroups.removeTeams":                      tier2,               // https://docs.slack.dev/reference/methods/admin.usergroups.removeTeams/
	"admin.usergroups.removeUsers":                      tier2,               // https://docs.slack.dev/reference/methods/admin.usergroups.removeUsers/
	"admin.usergroups.update":                           tier1,               // https://docs.slack.dev/reference/methods/admin.usergroups.update/
	"admin.usergroups.uploadUsers":                      tier2,               // https://docs.slack.dev/reference/methods/admin.usergroups.uploadUsers/
	"admin.users.access.pause":                          tier2,               // https://docs.slack.dev/reference/methods/admin.users.access.pause/
	"admin.users.access.resume":                         tier2,               // https://docs.slack.dev/reference/methods/admin.users.access.resume/
	"admin.users.deactivate":                            tier2,               // https://docs.slack.dev/reference/methods/admin.users.deactivate/
	"admin.workflows.triggers.types.permissions.lookup": tier2,               // https://docs.slack.dev/reference/methods/admin.workflows.triggers.types.permissions.lookup/
	"admin.workflows.triggers.types.permissions.set":    tier3,               // https://docs.slack.dev/reference/methods/admin.workflows.triggers.types.permissions.set/
	"apps.activities.list":                              tier3,               // https://docs.slack.dev/reference/methods/apps.activities.list/
	"apps.auth.external.delete":                         tier4,               // https://docs.slack.dev/reference/methods/apps.auth.external.delete/
	"apps.auth.external.get":                            tier3,               // https://docs.slack.dev/reference/methods/apps.auth.external.get/
	"apps.collaborators.add":                            tier2,               // https://docs.slack.dev/reference/methods/apps.collaborators.add/
	"apps.collaborators.list":                           tier2,               // https://docs.slack.dev/reference/methods/apps.collaborators.list/
	"apps.collaborators.remove":                         tier1,               // https://docs.slack.dev/reference/methods/apps.collaborators.remove/
	"apps.connectManager":                               tier1,               // https://docs.slack.dev/reference/methods/apps.connectManager/
	"apps.datastore.bulkDelete":                         tier3,               // https://docs.slack.dev/reference/methods/apps.datastore.bulkDelete/
	"apps.datastore.bulkGet":                            tier3,               // https://docs.slack.dev/reference/methods/apps.datastore.bulkGet/
	"apps.datastore.bulkPut":                            tier3,               // https://docs.slack.dev/reference/methods/apps.datastore.bulkPut/
	"apps.datastore.count":                              tier3,               // https://docs.slack.dev/reference/methods/apps.datastore.count/
	"apps.datastore.delete":                             tier4,               // https://docs.slack.dev/reference/methods/apps.datastore.delete/
	"apps.datastore.get":                                tier4,               // https://docs.slack.dev/reference/methods/apps.datastore.get/
	"apps.datastore.put":                                tier4,               // https://docs.slack.dev/reference/methods/apps.datastore.put/
	"apps.datastore.query":                              tier4,               // https://docs.slack.dev/reference/methods/apps.datastore.query/
	"apps.datastore.update":                             tier4,               // https://docs.slack.dev/reference/methods/apps.datastore.update/
	"apps.disconnectManager":                            tier1,               // https://docs.slack.dev/reference/methods/apps.disconnectManager/
	"apps.icon.set":                                     tier2,               // https://docs.slack.dev/reference/methods/apps.icon.set/
	"apps.managed.permissions.set":                      tier2,               // https://docs.slack.dev/reference/methods/apps.managed.permissions.set/
	"apps.managed.teamAccess.revoke":                    tier2,               // https://docs.slack.dev/reference/methods/apps.managed.teamAccess.revoke/
	"apps.managedInstall":                               tier2,               // https://docs.slack.dev/reference/methods/apps.managedInstall/
	"apps.user.connection.bulkUpdate":                   tier2,               // https://docs.slack.dev/reference/methods/apps.user.connection.bulkUpdate/
	"apps.user.connection.requestAuth":                  tier2,               // https://docs.slack.dev/reference/methods/apps.user.connection.requestAuth/
	"assistant.search.context":                          tierAssistantSearch, // https://docs.slack.dev/reference/methods/assistant.search.context/
	"assistant.search.info":                             tier2,               // https://docs.slack.dev/reference/methods/assistant.search.info/
	"canvases.getContent":                               tier3,               // https://docs.slack.dev/reference/methods/canvases.getContent/
	"entity.acknowledgeCommentAction":                   tier3,               // https://docs.slack.dev/reference/methods/entity.acknowledgeCommentAction/
	"entity.presentComments":                            tier3,               // https://docs.slack.dev/reference/methods/entity.presentComments/
	"entity.presentDetails":                             tier3,               // https://docs.slack.dev/reference/methods/entity.presentDetails/
	"functions.distributions.permissions.add":           tier3,               // https://docs.slack.dev/reference/methods/functions.distributions.permissions.add/
	"functions.distributions.permissions.list":          tier3,               // https://docs.slack.dev/reference/methods/functions.distributions.permissions.list/
	"functions.distributions.permissions.remove":        tier3,               // https://docs.slack.dev/reference/methods/functions.distributions.permissions.remove/
	"functions.distributions.permissions.set":           tier3,               // https://docs.slack.dev/reference/methods/functions.distributions.permissions.set/
	"functions.workflows.steps.list":                    tier3,               // https://docs.slack.dev/reference/methods/functions.workflows.steps.list/
	"functions.workflows.steps.responses.export":        tier3,               // https://docs.slack.dev/reference/methods/functions.workflows.steps.responses.export/
	"oauth.v2.beginShortTokenRotation":                  tier2,               // https://docs.slack.dev/reference/methods/oauth.v2.beginShortTokenRotation/
	"oauth.v2.completeShortTokenRotation":               tier2,               // https://docs.slack.dev/reference/methods/oauth.v2.completeShortTokenRotation/
	"oauth.v2.user.access":                              tier4,               // https://docs.slack.dev/reference/methods/oauth.v2.user.access/
	"slackbot.feedback.list":                            tier2,               // https://docs.slack.dev/reference/methods/slackbot.feedback.list/
	"slackbot.skillSets.create":                         tier2,               // https://docs.slack.dev/reference/methods/slackbot.skillSets.create/
	"slackbot.skillSets.delete":                         tier2,               // https://docs.slack.dev/reference/methods/slackbot.skillSets.delete/
	"slackbot.skillSets.info":                           tier3,               // https://docs.slack.dev/reference/methods/slackbot.skillSets.info/
	"slackbot.skillSets.items.add":                      tier3,               // https://docs.slack.dev/reference/methods/slackbot.skillSets.items.add/
	"slackbot.skillSets.items.remove":                   tier3,               // https://docs.slack.dev/reference/methods/slackbot.skillSets.items.remove/
	"slackbot.skillSets.library.add":                    tier3,               // https://docs.slack.dev/reference/methods/slackbot.skillSets.library.add/
	"slackbot.skillSets.library.remove":                 tier3,               // https://docs.slack.dev/reference/methods/slackbot.skillSets.library.remove/
	"slackbot.skillSets.list":                           tier3,               // https://docs.slack.dev/reference/methods/slackbot.skillSets.list/
	"slackbot.skillSets.update":                         tier3,               // https://docs.slack.dev/reference/methods/slackbot.skillSets.update/
	"slackbot.skills.create":                            tier2,               // https://docs.slack.dev/reference/methods/slackbot.skills.create/
	"slackbot.skills.delete":                            tier2,               // https://docs.slack.dev/reference/methods/slackbot.skills.delete/
	"slackbot.skills.info":                              tier3,               // https://docs.slack.dev/reference/methods/slackbot.skills.info/
	"slackbot.skills.library.add":                       tier3,               // https://docs.slack.dev/reference/methods/slackbot.skills.library.add/
	"slackbot.skills.library.remove":                    tier3,               // https://docs.slack.dev/reference/methods/slackbot.skills.library.remove/
	"slackbot.skills.list":                              tier3,               // https://docs.slack.dev/reference/methods/slackbot.skills.list/
	"slackbot.skills.update":                            tier3,               // https://docs.slack.dev/reference/methods/slackbot.skills.update/
	"slackbot.traces.list":                              tier3,               // https://docs.slack.dev/reference/methods/slackbot.traces.list/
	"todos.create":                                      tier2,               // https://docs.slack.dev/reference/methods/todos.create/
	"todos.list":                                        tier3,               // https://docs.slack.dev/reference/methods/todos.list/
	"todos.update":                                      tier3,               // https://docs.slack.dev/reference/methods/todos.update/
	"workflows.triggers.permissions.add":                tier3,               // https://docs.slack.dev/reference/methods/workflows.triggers.permissions.add/
	"workflows.triggers.permissions.list":               tier3,               // https://docs.slack.dev/reference/methods/workflows.triggers.permissions.list/
	"workflows.triggers.permissions.remove":             tier3,               // https://docs.slack.dev/reference/methods/workflows.triggers.permissions.remove/
	"workflows.triggers.permissions.set":                tier3,               // https://docs.slack.dev/reference/methods/workflows.triggers.permissions.set/
}
