package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/integration/slack"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type SlackInboxSecrets interface {
	ReadProjectAvailableSecretPayload(
		context.Context,
		secretstore.ReadProjectAvailableSecretPayloadInput,
	) (secretstore.SecretPayloadRecord, error)
	GetProjectAvailableSecret(
		context.Context,
		uuid.UUID,
		uuid.UUID,
		uuid.UUID,
	) (secretstore.ProjectSecretAccessRecord, error)
}

type SlackInboxIntegrations interface {
	HasIntegrationLaunchOwner(
		context.Context, uuid.UUID, uuid.UUID, integrationstore.ConversationAddress,
	) (bool, error)
	GetIntegrationProfileChoice(
		context.Context, uuid.UUID, uuid.UUID, uuid.UUID,
	) (integrationstore.IntegrationProfileChoiceRecord, error)
	GetIntegration(
		context.Context,
		uuid.UUID,
		uuid.UUID,
	) (integrationstore.IntegrationRecord, error)
	GetConversationDisplayName(
		context.Context, uuid.UUID, uuid.UUID, integrationstore.ConversationAddress,
	) (string, error)
}

type SlackInboxActors interface {
	ListActorDisplayNames(
		context.Context, uuid.UUID, executionstore.ActorProvider, string, []string,
	) (map[string]string, error)
}

type SlackIntegrationInboxProvider struct {
	config       slack.OAuthConfig
	secrets      SlackInboxSecrets
	integrations SlackInboxIntegrations
	actors       SlackInboxActors
}

func NewSlackIntegrationInboxProvider(
	config slack.OAuthConfig,
	secrets SlackInboxSecrets,
	integrations SlackInboxIntegrations,
	actors SlackInboxActors,
) *SlackIntegrationInboxProvider {
	return &SlackIntegrationInboxProvider{config: config, secrets: secrets, integrations: integrations, actors: actors}
}

func (p *SlackIntegrationInboxProvider) requestAccess(
	ctx context.Context,
	integrationSetup integrationstore.IntegrationRecord,
) (slack.OAuthConfig, string, func(context.Context) error, error) {
	if p.secrets == nil || p.integrations == nil {
		return slack.OAuthConfig{}, "", nil, fmt.Errorf("slack secret and integration resolvers are required")
	}
	if integrationSetup.Provider != integrationdefinition.ProviderSlack {
		return slack.OAuthConfig{}, "", nil, storeerr.ErrUnauthorized
	}
	if err := checkIntegrationSetup(ctx, p.integrations, integrationSetup); err != nil {
		return slack.OAuthConfig{}, "", nil, err
	}
	record, err := p.secrets.ReadProjectAvailableSecretPayload(ctx, secretstore.ReadProjectAvailableSecretPayloadInput{
		OrgID:     integrationSetup.OrgID,
		ProjectID: integrationSetup.ProjectID,
		SecretID:  integrationSetup.CredentialSecretID,
		Kind:      secrets.KindSlackAppCredentials,
	})
	if err != nil {
		return slack.OAuthConfig{}, "", nil, err
	}
	credentials, err := slack.AppCredentialsFromPayload(record.Payload)
	if err != nil {
		return slack.OAuthConfig{}, "", nil, err
	}
	check := func(ctx context.Context) error {
		return CheckCredentialAccess(ctx, p.integrations, p.secrets, integrationSetup, record.CurrentVersionID)
	}
	config := p.config
	config.HTTPClient = slack.WithRequestCheck(config.HTTPClient, check)
	identity, err := slack.ParseInstallIdentity(integrationSetup.ProviderIdentity)
	if err != nil {
		return slack.OAuthConfig{}, "", nil, err
	}
	if err := slack.CheckIdentity(ctx, config, credentials.BotToken, slack.Identity{
		AppID:       integrationSetup.ProviderAccountRef,
		WorkspaceID: integrationSetup.ProviderTenantID,
		BotUserID:   identity.BotUserID,
	}); err != nil {
		return slack.OAuthConfig{}, "", nil, err
	}
	return config, credentials.BotToken, check, nil
}

func NormalizeSlackIntegrationEvent(
	integrationSetup integrationstore.IntegrationRecord,
	payload []byte,
) (IntegrationEvent, bool, error) {
	envelope, identity, access, err := slackInboxEnvelope(integrationSetup, payload)
	if err != nil || access == slack.MessageBlocked {
		return IntegrationEvent{}, false, err
	}
	normalized, err := normalizeSlackMessage(integrationSetup, envelope, identity.BotUserID)
	return normalized, err == nil, err
}

func normalizeSlackMessage(
	integrationSetup integrationstore.IntegrationRecord, envelope slack.EventsEnvelope, botUserID string,
) (IntegrationEvent, error) {
	event := envelope.Event
	mentioned := event.Type == "app_mention" || slackMentionsUser(event.Text, botUserID)
	scope := integrationdefinition.SlackScope{ChannelID: event.Channel}
	if event.ChannelType == "im" || strings.HasPrefix(event.Channel, "D") {
		mentioned = true
	} else {
		scope.ThreadTS = event.ThreadTS
		if scope.ThreadTS == "" {
			scope.ThreadTS = event.TS
		}
	}
	integrationActor, err := executionstore.IntegrationActorParams(integrationSetup, event.User, nil)
	if err != nil {
		return IntegrationEvent{}, err
	}
	key, sibling := slack.InputIdempotencyKeyPair(envelope)
	result := IntegrationEvent{
		Event: integrationdefinition.Event{
			Scope:     integrationdefinition.Scope{Slack: &scope},
			Kind:      integrationdefinition.EventMessage,
			Mentioned: mentioned,
		},
		SemanticKey:            key,
		Sibling:                &executionstore.InboxMessageSibling{Key: sibling},
		Actor:                  integrationActor,
		DeliveryMode:           executionstore.DeliveryModeSteering,
		CancelOpenInteractions: true,
	}
	if len(event.Files) > 0 {
		result.Sibling.AttachmentNotice = "Files for the previous Slack message."
	}
	if err := result.Event.Validate(); err != nil {
		return IntegrationEvent{}, err
	}
	result.ContentBlocks, err = json.Marshal([]map[string]any{{"type": "text", "text": strings.TrimSpace(event.Text)}})
	return result, err
}

func slackInboxEnvelope(
	integrationSetup integrationstore.IntegrationRecord,
	payload []byte,
) (slack.EventsEnvelope, slack.InstallIdentity, slack.MessageAccess, error) {
	if integrationSetup.Provider != integrationdefinition.ProviderSlack {
		return slack.EventsEnvelope{}, slack.InstallIdentity{}, slack.MessageBlocked, storeerr.ErrUnauthorized
	}
	envelope, err := slack.DecodeEventsEnvelope(payload)
	if err != nil {
		return envelope, slack.InstallIdentity{}, slack.MessageBlocked, err
	}
	identity, err := slack.ParseInstallIdentity(integrationSetup.ProviderIdentity)
	if err != nil {
		return envelope, identity, slack.MessageBlocked, err
	}
	providerIdentity := slack.Identity{
		AppID:       integrationSetup.ProviderAccountRef,
		WorkspaceID: integrationSetup.ProviderTenantID,
		BotUserID:   identity.BotUserID,
	}
	if !slack.EventCallbackEnvelope(envelope) {
		return envelope, identity, slack.MessageBlocked, nil
	}
	if !slack.ValidateRuntimeBotAuthorization(providerIdentity, envelope) {
		return envelope, identity, slack.MessageBlocked, storeerr.ErrUnauthorized
	}
	event := envelope.Event
	access := slack.CheckMessage(providerIdentity, envelope, integrationSetup.Settings)
	if access == slack.MessageBlocked {
		return envelope, identity, slack.MessageBlocked, nil
	}
	if event.TS == "" || event.Channel == "" || envelope.EventID == "" {
		return envelope, identity, slack.MessageBlocked, fmt.Errorf("slack message lacks a durable identity")
	}
	return envelope, identity, access, nil
}

func slackMentionsUser(text, user string) bool {
	for {
		_, remaining, ok := strings.Cut(text, "<@")
		if !ok {
			return false
		}
		token, rest, ok := strings.Cut(remaining, ">")
		if !ok {
			return false
		}
		id, _, _ := strings.Cut(token, "|")
		if id == user {
			return true
		}
		text = rest
	}
}

func (p *SlackIntegrationInboxProvider) Expand(
	ctx context.Context,
	integrationSetup integrationstore.IntegrationRecord,
	payload []byte,
) (IntegrationInboxExpansion, error) {
	return p.ExpandRouted(ctx, integrationSetup, payload, nil)
}

func (p *SlackIntegrationInboxProvider) ExpandRouted(
	ctx context.Context, integrationSetup integrationstore.IntegrationRecord, payload []byte,
	routeEvent func(IntegrationEvent) (bool, error),
) (IntegrationInboxExpansion, error) {
	envelope, identity, access, err := slackInboxEnvelope(integrationSetup, payload)
	if err != nil || access == slack.MessageBlocked {
		return IntegrationInboxExpansion{}, err
	}
	normalized, err := normalizeSlackMessage(integrationSetup, envelope, identity.BotUserID)
	if err != nil {
		return IntegrationInboxExpansion{}, err
	}
	// Keep the no-network prefilter for ordinary messages. Ambiguous Slack
	// Connect messages must be verified before reserving a launch or replying.
	if access == slack.MessageAllowed && routeEvent != nil {
		if routed, err := routeEvent(normalized); err != nil || !routed {
			return IntegrationInboxExpansion{}, err
		}
	}
	config, token, check, err := p.requestAccess(ctx, integrationSetup)
	if err != nil {
		return IntegrationInboxExpansion{}, err
	}
	event := envelope.Event
	var verifiedUser, verifiedChannel string
	if access != slack.MessageAllowed {
		var allowed bool
		if access == slack.VerifyMember {
			verifiedUser, allowed, err = slack.VerifyWorkspaceMember(ctx, config, token, event.User, envelope.TeamID)
		} else {
			verifiedChannel, allowed, err = slack.VerifySharedChannel(ctx, config, token, event.Channel)
		}
		if err != nil || !allowed {
			return IntegrationInboxExpansion{}, err
		}
		if routeEvent != nil {
			if routed, err := routeEvent(normalized); err != nil || !routed {
				return IntegrationInboxExpansion{}, err
			}
		}
	}
	kind, ref, _ := normalized.Event.Scope.Conversation()
	route := slack.InboundRoute{ScopeKind: kind, ScopeRef: ref, AppendOnly: !normalized.Event.Mentioned}
	enrichCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	newConversation := false
	if kind == "thread" && normalized.Event.Mentioned {
		hasOwner, err := p.integrations.HasIntegrationLaunchOwner(enrichCtx, integrationSetup.ProjectID,
			integrationSetup.ID, integrationstore.ConversationAddress{Kind: kind, Ref: ref})
		newConversation = err == nil && !hasOwner
	}
	history, status, _ := slack.FetchRecentContextMessages(
		enrichCtx,
		config,
		token,
		event,
		route,
		newConversation,
	)
	var stored map[string]string
	if p.actors != nil {
		stored, _ = p.actors.ListActorDisplayNames(
			enrichCtx,
			integrationSetup.ProjectID,
			normalized.Actor.Provider,
			normalized.Actor.ProviderTenantID,
			slack.ReferencedUserIDs(event, history),
		)
	}
	if verifiedUser != "" && stored[event.User] == "" {
		if stored == nil {
			stored = make(map[string]string)
		}
		stored[event.User] = verifiedUser
	}
	channelName, _ := p.integrations.GetConversationDisplayName(
		enrichCtx,
		integrationSetup.ProjectID,
		integrationSetup.ID,
		integrationstore.ConversationAddress{Kind: kind, Ref: ref},
	)
	if channelName == "" {
		channelName = verifiedChannel
	}
	labels, _, _ := slack.ResolveDisplayLabels(
		enrichCtx,
		config,
		token,
		slack.DisplayLabelInput{ChannelDisplayName: channelName,
			Event:                  event,
			HistoryMessages:        history,
			BotUserID:              identity.BotUserID,
			BotDisplayName:         integrationSetup.ProviderAgentDisplayName,
			StoredUserDisplayNames: stored,
		},
	)
	if err := check(ctx); err != nil {
		return IntegrationInboxExpansion{}, err
	}
	normalized.DisplayName = labels.Channels[event.Channel]
	if name := labels.StoredDisplayName(event.User); name != "" {
		normalized.Actor.DisplayName = &name
	}
	raw := slack.MessageText(event.Text, event.Blocks, event.Attachments)
	text := labels.RenderText(raw)
	display := labels.RenderDisplayText(raw)
	var historyText string
	if status == "fetched" {
		historyText = slack.FormatRecentContext(history, event, labels)
		if historyText == "" {
			status = "empty"
		}
	}
	_, contextText := slack.ModelInputTextParts(event, route, newConversation, historyText, labels)
	blocks := []map[string]any{
		{"type": "text", "text": contextText, "metadata": map[string]string{"omnara_hidden": "true"}},
	}
	if text != "" {
		block := map[string]any{"type": "text", "text": text}
		if text != display && utf8.RuneCountInString(display) <= 512 {
			block["metadata"] = map[string]string{"omnara_display_text": display}
		}
		blocks = append(blocks, block)
	}
	slackFiles := slices.Clone(event.Files)
	if event.ThreadTS != "" && event.ThreadTS != event.TS {
		for _, message := range history {
			for _, file := range message.Files {
				if !slices.ContainsFunc(slackFiles, func(added slack.File) bool { return added.ID == file.ID }) {
					slackFiles = append(slackFiles, file)
				}
			}
		}
	}
	downloads, err := slack.DownloadEventFiles(ctx, config, token, slackFiles, slackInboxFileOptions())
	if err != nil {
		return IntegrationInboxExpansion{}, err
	}
	if err := check(ctx); err != nil {
		return IntegrationInboxExpansion{}, err
	}
	files := map[string]IntegrationInboxFile{}
	for i := range downloads {
		file := &downloads[i]
		if len(file.Content) == 0 || file.ContentType == "" {
			continue
		}
		if file.FileID == "" {
			return IntegrationInboxExpansion{}, fmt.Errorf("downloaded Slack attachment has no stable file ID")
		}
		id, err := uuid.NewV7()
		if err != nil {
			return IntegrationInboxExpansion{}, err
		}
		expected := artifactstore.PreparedArtifact{
			ID:          id,
			ContentType: file.ContentType,
			Filename:    file.Filename,
			Digest:      blobstore.ContentDigest(file.Content),
			SizeBytes:   int64(len(file.Content)),
		}
		normalized.Files = append(
			normalized.Files,
			executionstore.InboxPlannedFile{ArtifactID: id, ProviderFileID: file.FileID, Expected: &expected},
		)
		files[file.FileID] = IntegrationInboxFile{
			Content:     file.Content,
			ContentType: file.ContentType,
			Filename:    file.Filename,
		}
		blocks = append(blocks, map[string]any{"type": "media_ref", "artifact_id": id.String()})
		file.Status = slack.EventFileStatusPrepared
	}
	if summary := slack.SkippedFileSummary(downloads); summary != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": "\n" + summary})
	}
	if len(event.Files) > 0 {
		neutral := event
		neutral.Text = "Files for the previous Slack message."
		notice, hidden := slack.ModelInputTextParts(
			neutral,
			slack.InboundRoute{ScopeKind: kind, ScopeRef: ref, AppendOnly: true},
			false,
			"",
			labels,
		)
		normalized.Sibling.AttachmentNotice = hidden + notice
		if summary := slack.SkippedFileSummary(downloads); summary != "" {
			normalized.Sibling.AttachmentNotice += "\n" + summary
		}
	}
	normalized.Metadata, err = slack.InboundEventMetadata("slack", envelope, route, status, downloads)
	if err != nil {
		return IntegrationInboxExpansion{}, err
	}
	normalized.ContentBlocks, err = json.Marshal(blocks)
	if err != nil {
		return IntegrationInboxExpansion{}, err
	}
	return IntegrationInboxExpansion{Event: &normalized, Files: files}, nil
}

func slackInboxFileOptions() slack.FileDownloadOptions {
	return slack.FileDownloadOptions{
		MaxFiles:         20,
		MaxFileBytes:     10 * 1024 * 1024,
		MaxTotalBytes:    int(modelcontext.MaxResolvedMediaBytes),
		MaxFilenameBytes: 255,
		AcceptMediaType:  modelcontext.IsAttachmentMedia,
		DefaultFilename:  modelcontext.MediaFilename,
	}
}

func (p *SlackIntegrationInboxProvider) DownloadFile(
	ctx context.Context,
	integrationSetup integrationstore.IntegrationRecord,
	payload []byte,
	fileID string,
) (IntegrationInboxFile, error) {
	envelope, _, access, err := slackInboxEnvelope(integrationSetup, payload)
	if err != nil {
		return IntegrationInboxFile{}, err
	}
	if access == slack.MessageBlocked {
		return IntegrationInboxFile{}, fmt.Errorf("receipt is not a Slack message")
	}
	selected := slack.File{ID: fileID}
	for _, file := range envelope.Event.Files {
		if file.ID == fileID {
			selected = file
			break
		}
	}
	config, token, check, err := p.requestAccess(ctx, integrationSetup)
	if err != nil {
		return IntegrationInboxFile{}, err
	}
	downloads, err := slack.DownloadEventFiles(ctx, config, token, []slack.File{selected}, slackInboxFileOptions())
	if err != nil {
		return IntegrationInboxFile{}, err
	}
	if err := check(ctx); err != nil {
		return IntegrationInboxFile{}, err
	}
	if len(downloads) != 1 || len(downloads[0].Content) == 0 {
		return IntegrationInboxFile{}, fmt.Errorf("frozen Slack attachment is unavailable")
	}
	file := downloads[0]
	return IntegrationInboxFile{Content: file.Content, ContentType: file.ContentType, Filename: file.Filename}, nil
}

func (p *SlackIntegrationInboxProvider) acknowledge(
	ctx context.Context,
	integrationSetup integrationstore.IntegrationRecord,
	payload []byte,
) error {
	envelope, _, access, err := slackInboxEnvelope(integrationSetup, payload)
	if err != nil || access == slack.MessageBlocked {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	config, token, _, err := p.requestAccess(ctx, integrationSetup)
	if err != nil {
		return err
	}
	result, err := slack.AddReaction(
		ctx,
		config,
		token,
		envelope.Event.Channel,
		envelope.Event.TS,
		slack.InboundReaction,
	)
	return slackFeedbackError(result, err)
}
