package cronschedule

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/omnara-ai/omnara/internal/dbsafe"
)

const (
	MaxMessageTemplateBytes = 64 * 1024
	maxRenderedMessageBytes = 64 * 1024
)

func MessageData(name string, firedAt time.Time, lastFiredAt *time.Time) map[string]string {
	return messageData(name, firedAt, lastFiredAt, firedAt.UTC().Format("2006-01-02"))
}

func messageData(name string, firedAt time.Time, lastFiredAt *time.Time, localDate string) map[string]string {
	lastFired := ""
	if lastFiredAt != nil {
		lastFired = lastFiredAt.UTC().Format(time.RFC3339)
	}
	return map[string]string{
		".trigger.name":          name,
		".trigger.fired_at":      firedAt.UTC().Format(time.RFC3339),
		".trigger.last_fired_at": lastFired,
		".trigger.local_date":    localDate,
		`"{{"`:                   "{{",
	}
}

func OccurrenceMessageData(
	name string,
	firedAt time.Time,
	lastFiredAt *time.Time,
	dueAt time.Time,
	timezone string,
) (map[string]string, error) {
	location, err := time.LoadLocation(timezone)
	if err != nil {
		return nil, err
	}
	return messageData(name, firedAt, lastFiredAt, dueAt.In(location).Format("2006-01-02")), nil
}

func ValidateMessageTemplate(messageTemplate string) error {
	if err := dbsafe.Text(messageTemplate); err != nil {
		return fmt.Errorf("invalid message template: %w", err)
	}
	_, err := RenderMessage(messageTemplate, MessageData("sample", time.Time{}, nil))
	return err
}

func RenderMessage(messageTemplate string, data map[string]string) (string, error) {
	if len(messageTemplate) > MaxMessageTemplateBytes {
		return "", fmt.Errorf(
			"invalid message template: source exceeds %d bytes",
			MaxMessageTemplateBytes,
		)
	}
	var rendered strings.Builder
	rest := messageTemplate
	for {
		text, action, found := strings.Cut(rest, "{{")
		rendered.WriteString(text)
		if rendered.Len() > maxRenderedMessageBytes {
			return "", errors.New("invalid message template: rendered message exceeds size limit")
		}
		if !found {
			break
		}
		placeholder, after, closed := strings.Cut(action, "}}")
		placeholder = strings.TrimSpace(placeholder)
		value, known := data[placeholder]
		if !closed || !known {
			line := 1 + strings.Count(messageTemplate[:len(messageTemplate)-len(action)], "\n")
			return "", fmt.Errorf("invalid message template: unsupported placeholder on line %d", line)
		}
		rendered.WriteString(value)
		rest = after
	}
	message := rendered.String()
	if err := dbsafe.Text(message); err != nil {
		return "", fmt.Errorf("invalid message template: rendered message %w", err)
	}
	return message, nil
}
