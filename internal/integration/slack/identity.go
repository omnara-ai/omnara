package slack

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/omnara-ai/omnara/internal/integrationdefinition"
)

func CheckIdentity(ctx context.Context, config OAuthConfig, token string, expected Identity) error {
	if token == "" || expected.WorkspaceID == "" || expected.BotUserID == "" {
		return errors.New("slack token and expected workspace/bot identity are required")
	}
	var response struct {
		OK     bool   `json:"ok"`
		Error  string `json:"error"`
		TeamID string `json:"team_id"`
		UserID string `json:"user_id"`
		BotID  string `json:"bot_id"`
	}
	result, err := callFormAt(ctx, config.HTTPClient, config.APIURL, token, "auth.test", nil, &response)
	if err != nil {
		return err
	}
	if result != (APIResult{}) {
		return apiResultError("slack identity verification", result)
	}
	if !response.OK {
		return apiResultError("slack identity verification", ErrorResult(response.Error))
	}
	if response.TeamID != expected.WorkspaceID || response.UserID != expected.BotUserID || response.BotID == "" {
		return errors.New("slack token does not match the app's workspace and bot identity")
	}
	return nil
}

type SenderAccess int

const (
	SenderBlocked SenderAccess = iota
	SenderAllowed
	VerifyMember
)

// CheckSender applies the same policy to message authors and button clicks.
// An omitted team or an enterprise ID requires a workspace membership lookup.
func (i Identity) CheckSender(senderTeamID string, settings json.RawMessage) SenderAccess {
	if senderTeamID != "" && senderTeamID == i.WorkspaceID {
		return SenderAllowed
	}
	var access integrationdefinition.SlackSettings
	if json.Unmarshal(settings, &access) == nil && access.AllowExternalUsers {
		return SenderAllowed
	}
	if senderTeamID == "" || strings.HasPrefix(senderTeamID, "E") {
		return VerifyMember
	}
	return SenderBlocked
}
