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
		event, ok, err := NormalizeSlackIntegrationEvent(integration, receipt.Payload)
		if err != nil || !ok {
			return err
		}
		if len(receipt.Plan) == 0 && !event.Event.Mentioned {
			return nil
		}
		if event.Event.Mentioned && event.Event.Scope.Slack.ThreadTS != "" {
			// Slack sends both message and app_mention for a mention; only app_mention sends failure feedback.
			envelope, err := slack.DecodeEventsEnvelope(receipt.Payload)
			if err != nil || envelope.Event.Type != "app_mention" {
				return err
			}
		}
		scope = event.Event.Scope
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	config, token, _, err := p.requestAccess(ctx, integration)
	if err != nil {
		return err
	}
	result, err := slack.PostPlainMessage(ctx, config, slack.MessageTarget{
		Channel: scope.Slack.ChannelID, ThreadTS: scope.Slack.ThreadTS, BotToken: token,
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

func (p *SlackIntegrationInboxProvider) NotifyLaunchUnavailable(
	ctx context.Context, input IntegrationLaunchContext, message string,
) error {
	envelope, _, access, err := slackInboxMessage(input.Integration, input.Receipt.Payload)
	if err != nil || access != slack.MessageAllowed {
		return err
	}
	scope := input.Event.Event.Scope.Slack
	if scope == nil {
		return nil
	}
	if scope.ThreadTS != "" && envelope.Event.Type != "app_mention" {
		return nil
	}
	config, token, _, err := p.requestAccess(ctx, input.Integration)
	if err != nil {
		return err
	}
	result, err := slack.PostPlainMessage(ctx, config, slack.MessageTarget{
		Channel: scope.ChannelID, ThreadTS: scope.ThreadTS, BotToken: token,
	}, message)
	return slackFeedbackError(result, err)
}
