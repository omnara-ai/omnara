package integration

import (
	"context"
	"fmt"
	"time"

	"github.com/omnara-ai/omnara/internal/integration/slack"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
)

func (p *SlackIntegrationInboxProvider) NotifyInboxFailure(ctx context.Context,
	integration integrationstore.IntegrationRecord, receipt integrationstore.IntegrationInboxRecord, text string,
) error {
	if err := checkInboxFailureReceipt(integration, receipt, integrationdefinition.ProviderSlack); err != nil {
		return err
	}
	var scope integrationdefinition.Scope
	switch {
	case receipt.Source == integrationstore.IntegrationInboxSourceScheduled:
		var ok bool
		var err error
		scope, ok, err = scheduledInboxFailureScope(receipt, integrationdefinition.ProviderSlack)
		if err != nil || !ok {
			return err
		}
		if scope.Slack.ThreadTS == "" {
			return nil
		}
		if text == inboxFailureMessage {
			text = scheduledInboxFailureMessage
		}
	case receipt.Source == integrationstore.IntegrationInboxSourceState:
		event, err := inboxFailureSelectedEvent(ctx, p.integrations, receipt, integrationdefinition.ProviderSlack)
		if err != nil {
			return err
		}
		scope = event.Event.Scope
		if text == inboxFailureMessage {
			text = selectedInboxFailureMessage
		}
	case receipt.Source != integrationstore.IntegrationInboxSourceProvider:
		return nil
	default:
		return p.notifyMessageFailure(ctx, integration, receipt.Payload, len(receipt.Plan) == 0, text)
	}
	return p.postFeedback(ctx, integration, scope.Slack, "", text)
}

func (p *SlackIntegrationInboxProvider) NotifyLaunchUnavailable(
	ctx context.Context, input IntegrationLaunchContext, message string,
) error {
	return p.notifyMessageFailure(ctx, input.Integration, input.Receipt.Payload, true, message)
}

func (p *SlackIntegrationInboxProvider) notifyMessageFailure(
	ctx context.Context, integration integrationstore.IntegrationRecord, payload []byte, requireMention bool, text string,
) error {
	envelope, identity, access, err := slackInboxMessage(integration, payload)
	if err != nil || access == slack.MessageBlocked {
		return err
	}
	event, err := normalizeSlackMessage(integration, envelope, identity.BotUserID)
	if err != nil || (requireMention && !event.Event.Mentioned) {
		return err
	}
	scope := event.Event.Scope.Slack
	// Only one of Slack's paired message and app_mention events should get a reply.
	if event.Event.Mentioned && scope.ThreadTS != "" && envelope.Event.Type != "app_mention" {
		return nil
	}
	var verifyUser string
	if access == slack.VerifyMember {
		verifyUser = envelope.Event.User
	}
	return p.postFeedback(ctx, integration, scope, verifyUser, text)
}

func (p *SlackIntegrationInboxProvider) postFeedback(
	ctx context.Context, integration integrationstore.IntegrationRecord,
	scope *integrationdefinition.SlackScope, verifyUser, text string,
) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	config, token, _, err := p.requestAccess(ctx, integration)
	if err != nil {
		return err
	}
	if verifyUser != "" {
		_, member, err := slack.VerifyWorkspaceMember(ctx, config, token, verifyUser, integration.ProviderTenantID)
		if err != nil || !member {
			return err
		}
	}
	result, err := slack.PostPlainMessage(ctx, config, slack.MessageTarget{
		Channel: scope.ChannelID, ThreadTS: scope.ThreadTS, BotToken: token,
	}, text)
	return slackFeedbackError(result, err)
}

func slackFeedbackError(result slack.APIResult, err error) error {
	if err != nil {
		return err
	}
	if result.RateLimited || result.TransientFailure || result.PermanentFailure || result.DeliveryUnknown {
		return fmt.Errorf("slack feedback rejected: %s (%s)", result.Code, result.ProviderCode)
	}
	return nil
}
