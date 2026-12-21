package integration

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/integration/github"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func githubEventIntegration() integrationstore.IntegrationRecord {
	return integrationstore.IntegrationRecord{
		Settings:        json.RawMessage(`{}`),
		IntegrationKind: integrationdefinition.GitHubPR,
		ID:              uuid.New(),
		ProjectID:       uuid.New(), Provider: "github", ProviderTenantID: "123", ProviderAccountRef: "456",
		State:            integrationstore.IntegrationStateActive,
		ProviderIdentity: json.RawMessage(`{"bot_user_id":999,"bot_login":"helper[bot]"}`),
	}
}

func githubEventFixture(eventType string) githubEventPayload {
	human := github.User{ID: 71, Login: "human", Type: "User"}
	repo := github.Repository{ID: 1001, FullName: "owner/repository"}
	result := githubEventPayload{Webhook: github.Webhook{
		Action: "created", Sender: human, Installation: github.Installation{ID: 456}, Repository: repo,
	}}
	if eventType != "issue_comment" {
		result.PullRequest = &github.PullRequest{
			ID: 2001, Number: 42, Title: "Change", Body: "@helper review this",
			Base: github.Branch{Repo: &repo}, Head: github.Branch{SHA: strings.Repeat("b", 40)},
		}
	}
	switch eventType {
	case "issue_comment":
		result.Issue = &github.Issue{ID: 2001, Number: 42, PullRequest: &struct {
			URL string `json:"url"`
		}{URL: "https://api.github.com/repos/owner/repository/pulls/42"}}
		fallthrough
	case "pull_request_review_comment":
		result.Comment = &github.ReviewComment{
			DiscussionComment: github.DiscussionComment{ID: 3001, User: human, Body: "@helper please fix this"},
			Path:              "a.go", Side: "RIGHT", Line: new(15), StartLine: new(12), StartSide: "RIGHT", InReplyToID: 3000,
		}
	case "pull_request_review":
		result.Action = "submitted"
		result.Review = &githubReview{ID: 4001, User: human, State: "changes_requested", Body: "@helper please fix this"}
	case "pull_request":
		result.Action = "opened"
	}
	return result
}

func githubEventJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return raw
}

func TestGitHubNormalizeIntegrationEvents(t *testing.T) {
	t.Parallel()
	definition, _ := integrationdefinition.Lookup(integrationdefinition.GitHubPR)
	for _, tc := range []struct {
		eventType string
		kind      integrationdefinition.EventKind
		key       string
		human     bool
	}{
		{"issue_comment", integrationdefinition.EventDiscussionComment, "github:1001:discussion_comment:3001:created", true},
		{
			"pull_request_review_comment", integrationdefinition.EventReviewComment,
			"github:1001:review_comment:3001:created", true,
		},
		{"pull_request_review", integrationdefinition.EventReviewComment, "github:1001:review:4001:submitted", true},
		{"pull_request", integrationdefinition.EventPullRequestOpened, "github:1001:pull_request:2001:opened", false},
	} {
		t.Run(tc.eventType, func(t *testing.T) {
			t.Parallel()
			integrationSetup := githubEventIntegration()
			event, ok, err := NormalizeGitHubIntegrationEvent(integrationSetup,
				githubEventJSON(t, githubEventFixture(tc.eventType)))
			require.NoError(t, err, "normalize")
			require.True(t, ok, "normalize")
			if event.Event.Kind != tc.kind || event.SemanticKey != tc.key || event.CancelOpenInteractions != tc.human {
				t.Fatalf("event: %+v", event)
			}
			require.Equal(t, int64(1001), event.Event.Scope.GitHub.RepositoryID, "scope: %+v", event.Event.Scope)
			require.Equal(t, 42, event.Event.Scope.GitHub.PullRequest, "scope: %+v", event.Event.Scope)
			mentionSettings := testLaunchSettings(definition.IntegrationKind, integrationdefinition.TriggerMention)
			openSettings := testLaunchSettings(definition.IntegrationKind, integrationdefinition.TriggerPullRequestOpened)
			require.Equal(t, tc.human, definition.MatchesLaunch(mentionSettings, event.Event), "trigger: %+v", event.Event)
			require.NotEqual(t, tc.human, definition.MatchesLaunch(openSettings, event.Event), "trigger: %+v", event.Event)
			if event.DeliveryMode != executionstore.DeliveryModeSteering || event.Actor.ProviderUserID != "71" ||
				event.Actor.Provider != executionstore.ActorProviderIntegration ||
				event.Actor.ProviderTenantID != "github:github.com" || event.Actor.Metadata["source_label"] != "GitHub" {
				t.Fatalf("delivery/actor: %+v", event)
			}
			var blocks []map[string]string
			if json.Unmarshal(event.ContentBlocks, &blocks) != nil || len(blocks) != 1 || blocks[0]["type"] != "text" {
				t.Fatalf("blocks: %s", event.ContentBlocks)
			}
			var metadata GitHubEventMetadata
			if json.Unmarshal(event.Metadata, &metadata) != nil || metadata.RepositoryID != 1001 ||
				metadata.PullRequest != 42 || metadata.EventType != tc.eventType {
				t.Fatalf("metadata: %s", event.Metadata)
			}
			if tc.eventType == "pull_request_review_comment" &&
				(metadata.Line == nil || *metadata.Line != 15 || metadata.StartLine == nil || *metadata.StartLine != 12 ||
					metadata.Path != "a.go" || metadata.ReplyToID != 3000) {
				t.Fatalf("inline metadata: %s", event.Metadata)
			}
			if tc.eventType == "pull_request_review_comment" {
				for _, want := range []string{
					"a.go:15", "comment_id: 3001", "side: RIGHT", "start_line: 12",
					"in_reply_to_id: 3000", "@helper please fix this",
				} {
					assert.Contains(t, blocks[0]["text"], want, "inline input lacks")
				}
			}
		})
	}
}

func TestGitHubInlineInputDoesNotInventCurrentLineForOutdatedComments(t *testing.T) {
	payload := githubEventFixture("pull_request_review_comment")
	payload.Comment.Line, payload.Comment.StartLine = nil, nil
	payload.Comment.OriginalLine = new(15)
	event, ok, err := NormalizeGitHubIntegrationEvent(githubEventIntegration(), githubEventJSON(t, payload))
	require.NoError(t, err, "normalize")
	require.True(t, ok, "normalize")
	var blocks []map[string]string
	require.NoError(t, json.Unmarshal(event.ContentBlocks, &blocks), "blocks: %s", event.ContentBlocks)
	require.Len(t, blocks, 1, "blocks: %s", event.ContentBlocks)
	for _, want := range []string{"a.go", "original line 15; current line unavailable", "comment_id: 3001"} {
		assert.Contains(t, blocks[0]["text"], want, "outdated inline comment lacks")
	}
	require.NotContains(t, blocks[0]["text"], "a.go:15", "outdated comment was rendered as a current line")
}

func TestGitHubSynchronizeSteersAndUsesTransitionIdentity(t *testing.T) {
	t.Parallel()
	payload := githubEventFixture("pull_request")
	payload.Action, payload.Before, payload.After = "synchronize", strings.Repeat("a", 40), strings.Repeat("b", 40)
	event, ok, err := NormalizeGitHubIntegrationEvent(githubEventIntegration(), githubEventJSON(t, payload))
	if err != nil || !ok || event.DeliveryMode != executionstore.DeliveryModeSteering ||
		event.CancelOpenInteractions || event.Event.Mentioned || event.Event.Kind != integrationdefinition.EventCommit {
		t.Fatalf("commit: %+v %v %v", event, ok, err)
	}
	payload.Before = strings.Repeat("c", 40)
	other, ok, err := NormalizeGitHubIntegrationEvent(githubEventIntegration(), githubEventJSON(t, payload))
	if err != nil || !ok || event.SemanticKey == other.SemanticKey {
		t.Fatalf("force-push transition identity: %+v %v %v", other, ok, err)
	}
	payload.Before = strings.Repeat("a", 40)
	payload.PullRequest.UpdatedAt = time.Unix(1000, 0)
	other, ok, err = NormalizeGitHubIntegrationEvent(githubEventIntegration(), githubEventJSON(t, payload))
	if err != nil || !ok || event.SemanticKey == other.SemanticKey {
		t.Fatalf("repeated force-push transition: %+v %v %v", other, ok, err)
	}
}

func TestGitHubSelfPush(t *testing.T) {
	t.Parallel()
	bot := github.User{ID: 999, Login: "helper[bot]", Type: "Bot"}
	push := githubEventFixture("pull_request")
	push.Action, push.Sender = "synchronize", bot
	push.Before, push.After = strings.Repeat("a", 40), strings.Repeat("b", 40)
	address, ok := GitHubSelfPush(githubEventIntegration(), githubEventJSON(t, push))
	if !ok || address != (integrationstore.ConversationAddress{Kind: "pull_request", Ref: "1001#42"}) {
		t.Fatalf("bot push = %+v, %v", address, ok)
	}
	human := push
	human.Sender = github.User{ID: 71, Login: "human", Type: "User"}
	opened := githubEventFixture("pull_request")
	opened.Sender = bot
	comment := githubEventFixture("issue_comment")
	comment.Sender, comment.Comment.User = bot, bot
	others := map[string]githubEventPayload{"human push": human, "bot open": opened, "bot comment": comment}
	for name, payload := range others {
		_, ok := GitHubSelfPush(githubEventIntegration(), githubEventJSON(t, payload))
		assert.False(t, ok, "%s detected as bot push", name)
	}
}

func TestGitHubNormalizeIgnoresNonInputs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		edit func(*githubEventPayload)
	}{
		{"edited", func(p *githubEventPayload) { p.Action = "edited" }},
		{"deleted", func(p *githubEventPayload) { p.Action = "deleted" }},
		{"issue only", func(p *githubEventPayload) { p.Issue.PullRequest = nil }},
		{"self sender", func(p *githubEventPayload) { p.Sender.ID = 999 }},
		{"self author", func(p *githubEventPayload) { p.Comment.User.ID = 999 }},
		{"self login", func(p *githubEventPayload) { p.Sender.Login = "HELPER[bot]" }},
		{"other bot", func(p *githubEventPayload) { p.Comment.User.Type = "Bot" }},
		{"bot sender", func(p *githubEventPayload) { p.Sender.Type = "Bot" }},
		{"ambiguous objects", func(p *githubEventPayload) { p.PullRequest = &github.PullRequest{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload := githubEventFixture("issue_comment")
			tc.edit(&payload)
			_, ok, err := NormalizeGitHubIntegrationEvent(githubEventIntegration(), githubEventJSON(t, payload))
			require.NoError(t, err, "ignored input")
			require.False(t, ok, "ignored input")
		})
	}
	for _, raw := range []string{
		`{"zen":"Keep it logically awesome","hook":{"id":123}}`,
		`{"action":"deleted","installation":{"id":456}}`,
		`{"ref":"refs/heads/main","commits":[{"id":"abc"}]}`,
	} {
		integrationSetup := githubEventIntegration()
		integrationSetup.ProviderIdentity = nil
		_, ok, err := NormalizeGitHubIntegrationEvent(integrationSetup, []byte(raw))
		require.NoError(t, err, "unsupported input")
		require.False(t, ok, "unsupported input")
	}
}

func TestGitHubNormalizeRejectsWrongIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		edit func(*githubEventPayload, *integrationstore.IntegrationRecord)
	}{
		{"installation", func(p *githubEventPayload, _ *integrationstore.IntegrationRecord) {
			p.Installation.ID++
		}},
		{"app", func(p *githubEventPayload, _ *integrationstore.IntegrationRecord) {
			p.Installation.AppID = 321
		}},
		{"repository", func(p *githubEventPayload, _ *integrationstore.IntegrationRecord) { p.Repository.ID++ }},
		{"missing repository", func(p *githubEventPayload, _ *integrationstore.IntegrationRecord) {
			p.PullRequest.Base.Repo = nil
		}},
		{"PR number", func(p *githubEventPayload, _ *integrationstore.IntegrationRecord) {
			p.PullRequest.Number = 0
		}},
		{"comment ID", func(p *githubEventPayload, _ *integrationstore.IntegrationRecord) { p.Comment.ID = 0 }},
		{"sender", func(p *githubEventPayload, _ *integrationstore.IntegrationRecord) { p.Sender.ID++ }},
		{"bot identity absent", func(_ *githubEventPayload, c *integrationstore.IntegrationRecord) {
			c.ProviderIdentity = nil
		}},
		{"wrong provider", func(_ *githubEventPayload, c *integrationstore.IntegrationRecord) {
			c.Provider = "slack"
		}},
		{"noncanonical app", func(_ *githubEventPayload, c *integrationstore.IntegrationRecord) {
			c.ProviderTenantID = "0123"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			integrationSetup := githubEventIntegration()
			payload := githubEventFixture("pull_request_review_comment")
			tc.edit(&payload, &integrationSetup)
			_, ok, err := NormalizeGitHubIntegrationEvent(integrationSetup, githubEventJSON(t, payload))
			require.Error(t, err, "invalid input")
			require.False(t, ok, "invalid input")
		})
	}
}

func TestGitHubNormalizationStableOnRenameAndHeaderReplay(t *testing.T) {
	t.Parallel()
	integrationSetup := githubEventIntegration()
	payload := githubEventFixture("pull_request_review_comment")
	before, _, err := NormalizeGitHubIntegrationEvent(integrationSetup, githubEventJSON(t, payload))
	require.NoError(t, err)
	payload.Repository.FullName = "new-owner/new-name"
	raw := githubEventJSON(t, payload)
	raw = append([]byte(`{"event_type":"pull_request","delivery_id":"different",`), raw[1:]...)
	after, ok, err := NormalizeGitHubIntegrationEvent(integrationSetup, raw)
	if err != nil || !ok || before.SemanticKey != after.SemanticKey ||
		*before.Event.Scope.GitHub != *after.Event.Scope.GitHub || before.Event.Mentioned != after.Event.Mentioned {
		t.Fatalf("rename/replay changed identity: %+v %v", after, err)
	}
	require.Equal(t, integrationdefinition.EventReviewComment, after.Event.Kind, "renamed input: %+v", after)
	require.True(t, strings.HasPrefix(after.DisplayName, "new-owner/new-name#"), "renamed input: %+v", after)
	payload.Repository.ID++
	payload.PullRequest.Base.Repo.ID = payload.Repository.ID
	payload.Repository.FullName = "owner/repository"
	other, ok, err := NormalizeGitHubIntegrationEvent(integrationSetup, githubEventJSON(t, payload))
	if err != nil || !ok || other.Event.Scope.GitHub.RepositoryID == before.Event.Scope.GitHub.RepositoryID {
		t.Fatalf("name reuse: %+v %v", other, err)
	}
}

func TestGitHubMentionBoundaries(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		"@helper fix", "(@HELPER)", "@helper[bot]: fix", "hello\n@helper!", "@helper", "@helper.",
	} {
		assert.True(t, githubMentionsBot(body, "helper[bot]"), "missing mention: %q", body)
	}
	for _, body := range []string{"helper", "a@helper", "@helper-else", "@helper_else", "@helper[wrong]", "@helper.com"} {
		assert.False(t, githubMentionsBot(body, "helper[bot]"), "false mention: %q", body)
	}
}

func TestGitHubInboxAdapter(t *testing.T) {
	t.Parallel()
	f, provider := newGitHubFeedbackFixture(t)
	integrationSetup := f.integration
	expansion, err := provider.Expand(t.Context(), integrationSetup,
		githubEventJSON(t, githubEventFixture("issue_comment")))
	if err != nil || expansion.Event == nil || len(expansion.Files) != 0 {
		t.Fatalf("expansion: %+v %v", expansion, err)
	}
	if _, err = provider.DownloadFile(t.Context(), integrationSetup, nil, "file"); err == nil {
		t.Fatal("unexpected file download")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = provider.Expand(ctx, integrationSetup, []byte(`{}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled expansion: %v", err)
	}
	for _, raw := range [][]byte{nil, []byte("null"), []byte("[]"), []byte("{"), {0xff},
		[]byte(strings.Repeat(" ", integrationstore.IntegrationInboxMaxPayloadBytes+1))} {
		if _, _, err = NormalizeGitHubIntegrationEvent(integrationSetup, raw); err == nil {
			t.Fatal("accepted invalid JSON")
		}
	}
}

func TestGitHubReviewAndCommitPolicies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		eventType string
		edit      func(*githubEventPayload)
		wantEvent bool
		wantError bool
	}{
		{"empty approval", "pull_request_review", func(p *githubEventPayload) {
			p.Review.State, p.Review.Body = "approved", ""
		}, true, false},
		{"empty changes requested", "pull_request_review", func(p *githubEventPayload) {
			p.Review.State, p.Review.Body = "changes_requested", ""
		}, true, false},
		{"empty commented", "pull_request_review", func(p *githubEventPayload) {
			p.Review.State, p.Review.Body = "commented", ""
		}, false, false},
		{"whitespace commented", "pull_request_review", func(p *githubEventPayload) {
			p.Review.State, p.Review.Body = "commented", " \n\t\r"
		}, false, false},
		{"commented with body", "pull_request_review", func(p *githubEventPayload) {
			p.Review.State = "commented"
		}, true, false},
		{"blank review wrong sender", "pull_request_review", func(p *githubEventPayload) {
			p.Review.State, p.Review.Body = "commented", ""
			p.Sender.ID++
		}, false, true},
		{"pending review", "pull_request_review", func(p *githubEventPayload) {
			p.Action, p.Review.State = "edited", "pending"
		}, false, false},
		{"bad submitted state", "pull_request_review", func(p *githubEventPayload) {
			p.Review.State = "pending"
		}, false, true},
		{"review without identity", "pull_request_review", func(p *githubEventPayload) {
			p.Review.ID = 0
		}, false, true},
		{"PR closed", "pull_request", func(p *githubEventPayload) { p.Action = "closed" }, false, false},
		{"self PR open", "pull_request", func(p *githubEventPayload) { p.Sender.ID = 999 }, false, false},
		{"other bot PR open", "pull_request", func(p *githubEventPayload) { p.Sender.Type = "Bot" }, false, false},
		{"invalid commit", "pull_request", func(p *githubEventPayload) {
			p.Action, p.Before, p.After = "synchronize", "bad", strings.Repeat("b", 40)
		}, false, true},
		{"commit mismatches head", "pull_request", func(p *githubEventPayload) {
			p.Action, p.Before, p.After = "synchronize", strings.Repeat("a", 40), strings.Repeat("c", 40)
		}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload := githubEventFixture(tc.eventType)
			tc.edit(&payload)
			event, ok, err := NormalizeGitHubIntegrationEvent(githubEventIntegration(), githubEventJSON(t, payload))
			require.Equal(t, tc.wantEvent, ok, "policy: event=%+v err=%v", event, err)
			require.Equal(t, tc.wantError, err != nil, "policy: event=%+v err=%v", event, err)
			if tc.wantEvent && tc.eventType == "pull_request_review" {
				if !strings.Contains(string(event.ContentBlocks), "Review "+payload.Review.State+":") ||
					event.DeliveryMode != executionstore.DeliveryModeSteering || !event.CancelOpenInteractions {
					t.Fatalf("review lacks useful steering content: %+v", event)
				}
			}
		})
	}
}
