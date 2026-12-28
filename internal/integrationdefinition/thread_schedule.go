package integrationdefinition

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/cronschedule"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/publicid"
)

type ThreadScheduleSettings struct {
	AgentProfileID         string `json:"agent_profile_id"`
	ChannelID              string `json:"channel_id"`
	OpeningMessageTemplate string `json:"opening_message_template"`
	MessageTemplate        string `json:"message_template"`
}

type ScheduledThreadLaunch struct {
	ProfileID      uuid.UUID
	ChannelID      string
	OpeningMessage string
	Message        string
}

var (
	slackThreadSchedule   = newThreadScheduleDefinition(ProviderSlack)
	discordThreadSchedule = newThreadScheduleDefinition(ProviderDiscord)
)

func newThreadScheduleDefinition(provider Provider) *ScheduleDefinition {
	channelPattern := "^[CG][A-Z0-9]+$"
	channelDescription := "Use a Slack channel ID beginning with C or G. The bot must have access."
	providerSection := "In Slack"
	if provider == ProviderDiscord {
		channelPattern = discordID.String()
		channelDescription = "Use a Discord text or announcement channel ID, not a thread. The bot must have access."
		providerSection = "In Discord"
	}
	schema := json.RawMessage(fmt.Sprintf(`{
  "type": "object", "additionalProperties": false,
  "required": ["agent_profile_id", "channel_id", "opening_message_template", "message_template"],
  "x-omnara-sections": [
    {
      "icon": "omnara", "title": "In Omnara",
      "description": "Launches a new agent from this profile with the message as its initial prompt.",
      "fields": ["agent_profile_id", "message_template"]
    },
    {
      "icon": "integration", "title": %q,
      "description": "Starts a new thread in this channel on each run.",
      "fields": ["channel_id", "opening_message_template"]
    }
  ],
  "properties": {
    "agent_profile_id": {
      "type": "string", "minLength": 1, "title": "Agent profile", "x-omnara-control": "agent_profile"
    },
    "channel_id": {"type": "string", "pattern": %q, "title": "Channel ID", "description": %q},
    "opening_message_template": {
      "type": "string", "minLength": 1, "maxLength": %d, "title": "Opening message", "x-omnara-control": "textarea",
      "description": "Posted in the channel to start each run's thread. {{.trigger.name}} is the schedule name; {{.trigger.local_date}} is the run's date.",
      "default": "{{.trigger.name}} — {{.trigger.local_date}}"
    },
    "message_template": {
      "type": "string", "minLength": 1, "maxLength": %d, "title": "Message", "x-omnara-control": "textarea"
    }
  }
}`, providerSection, channelPattern, channelDescription, maxThreadOpeningCodepoints,
		cronschedule.MaxMessageTemplateBytes))
	return &ScheduleDefinition{
		InputSchema: schema,
		Description: "Start a fresh agent in a new channel thread on each run.",
		ValidateSettings: func(raw json.RawMessage) error {
			_, err := prepareThreadSchedule(raw, cronschedule.MessageData("schedule", time.Time{}, nil))
			return err
		},
		ValidatePlan: func(plan SchedulePlan) error { return validateThreadSchedulePlan(provider, plan) },
	}
}

func PrepareThreadSchedule(
	integrationKind Kind, raw json.RawMessage, occurrence cronschedule.Occurrence,
) (ScheduledThreadLaunch, error) {
	if _, err := ValidateScheduleSettings(integrationKind, raw); err != nil {
		return ScheduledThreadLaunch{}, err
	}
	data, err := occurrence.MessageData()
	if err != nil {
		return ScheduledThreadLaunch{}, err
	}
	return prepareThreadSchedule(raw, data)
}

func prepareThreadSchedule(raw json.RawMessage, data map[string]string) (ScheduledThreadLaunch, error) {
	settings, profileID, err := parseThreadScheduleSettings(raw)
	if err != nil {
		return ScheduledThreadLaunch{}, err
	}
	opening, err := renderThreadOpening(settings.OpeningMessageTemplate, data)
	if err != nil {
		return ScheduledThreadLaunch{}, err
	}
	message, err := cronschedule.RenderMessage(settings.MessageTemplate, data)
	if err != nil {
		return ScheduledThreadLaunch{}, err
	}
	return ScheduledThreadLaunch{
		ProfileID: profileID, ChannelID: settings.ChannelID, OpeningMessage: opening, Message: message,
	}, nil
}

func parseThreadScheduleSettings(raw json.RawMessage) (ThreadScheduleSettings, uuid.UUID, error) {
	var settings ThreadScheduleSettings
	if err := json.Unmarshal(raw, &settings); err != nil {
		return settings, uuid.Nil, err
	}
	profileID, err := publicid.Decode(publicid.KindAgentProfile, settings.AgentProfileID)
	if err != nil {
		return settings, uuid.Nil, fmt.Errorf("invalid agent_profile_id: %w", err)
	}
	return settings, profileID, nil
}

func validateThreadSchedulePlan(provider Provider, plan SchedulePlan) error {
	data, err := plan.Occurrence.MessageData()
	if err != nil {
		return err
	}
	settings, profileID, err := parseThreadScheduleSettings(plan.Settings)
	if err != nil {
		return err
	}
	if len(plan.Launches) != 1 || plan.Launches[0].Key != ScheduledLaunchKey {
		return fmt.Errorf("thread schedule requires one launch")
	}
	launch := plan.Launches[0]
	if launch.ProfileID != profileID {
		return fmt.Errorf("scheduled profile differs from integration settings")
	}
	if err := launch.Scope.Validate(provider); err != nil {
		return err
	}
	var matches bool
	switch provider {
	case ProviderSlack:
		matches = launch.Scope.Slack.ThreadTS != "" && launch.Scope.Slack.ChannelID == settings.ChannelID
	case ProviderDiscord:
		matches = launch.Scope.Discord.ThreadID != "" && launch.Scope.Discord.GuildID != "" &&
			launch.Scope.Discord.ChannelID == settings.ChannelID
	default:
		matches = false
	}
	if !matches {
		return fmt.Errorf("scheduled thread differs from its configured parent")
	}
	message, err := cronschedule.RenderMessage(settings.MessageTemplate, data)
	if err != nil {
		return err
	}
	content, err := json.Marshal([]map[string]string{{"type": "text", "text": message}})
	if err != nil {
		return err
	}
	content, err = AppendInputContext(plan.IntegrationName, launch.Scope, content)
	if err != nil {
		return err
	}
	if !jsoncanonical.Equal(content, launch.Content) {
		return fmt.Errorf("scheduled input differs from integration settings")
	}
	return nil
}

const maxThreadOpeningCodepoints = 2000

func renderThreadOpening(source string, data map[string]string) (string, error) {
	if strings.TrimSpace(source) == "" || utf8.RuneCountInString(source) > maxThreadOpeningCodepoints {
		return "", fmt.Errorf("opening message template must contain 1 to %d codepoints", maxThreadOpeningCodepoints)
	}
	rendered, err := cronschedule.RenderMessage(source, data)
	if err != nil {
		return "", fmt.Errorf("opening message: %w", err)
	}
	if strings.TrimSpace(rendered) == "" || utf8.RuneCountInString(rendered) > maxThreadOpeningCodepoints {
		return "", fmt.Errorf("rendered opening message must contain 1 to %d codepoints", maxThreadOpeningCodepoints)
	}
	return rendered, nil
}
