package httpapi

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/jsonschema"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestIntegrationCatalogStaticArgumentSchemas(t *testing.T) {
	t.Parallel()
	response, err := (strictOpenAPIServer{}).ListIntegrationDefinitions(t.Context(),
		openapi.ListIntegrationDefinitionsRequestObject{})
	require.NoError(t, err)
	catalog, ok := response.(openapi.ListIntegrationDefinitions200JSONResponse)
	require.True(t, ok)
	require.Len(t, catalog.Data, 3)
	for _, definition := range catalog.Data {
		t.Run(string(definition.IntegrationKind), func(t *testing.T) {
			t.Parallel()

			var destination json.RawMessage
			var destinationFields []string
			var operations []string
			switch integrationdefinition.Kind(definition.IntegrationKind) {
			case integrationdefinition.SlackThread:
				destination = json.RawMessage(`{"channel_id":"C123","thread_ts":"111.222"}`)
				destinationFields = []string{"channel_id", "thread_ts"}
				operations = []string{"read", "post_message"}
			case integrationdefinition.DiscordThread:
				destination = json.RawMessage(`{"channel_id":"123","thread_id":"456","guild_id":"789"}`)
				destinationFields = []string{"channel_id", "thread_id", "guild_id"}
				operations = []string{"read", "post_message"}
			case integrationdefinition.GitHubPR:
				destination = json.RawMessage(`{"repository_id":9007199254740993,"pull_request":42}`)
				destinationFields = []string{"repository_id", "pull_request"}
				operations = []string{
					"read", "discussion_comment", "review_comment", "reply", "start_review", "submit_review", "discard_review",
					"resolve_thread", "attach_pull_request", "detach_pull_request", "list_attached_pull_requests",
				}
			default:
				t.Fatalf("unexpected integration %q", definition.IntegrationKind)
			}
			require.ElementsMatch(t, operations, slices.Collect(maps.Keys(definition.Capabilities.Tools)))
			for operation, tool := range definition.Capabilities.Tools {
				require.NotEmpty(t, tool.Description)
				properties, ok := tool.InputSchema["properties"].(map[string]any)
				require.True(t, ok)
				kind := integrationdefinition.Kind(definition.IntegrationKind)
				catalogTool, ok := toolcatalog.LookupIntegrationTool(kind, operation)
				require.True(t, ok)
				if catalogTool.Scope == toolcatalog.IntegrationToolScopeIntegration {
					continue
				}
				for _, field := range destinationFields {
					if kind == integrationdefinition.GitHubPR {
						require.Contains(t, properties, field, operation)
					} else {
						require.NotContains(t, properties, field, operation)
					}
				}
			}
			read, err := json.Marshal(definition.Capabilities.Tools["read"].InputSchema)
			require.NoError(t, err)
			require.NoError(t, jsonschema.Validate(read, json.RawMessage(`{}`)))
			if definition.IntegrationKind == openapi.IntegrationKindGitHubPR {
				require.NoError(t, jsonschema.Validate(read, destination), "GitHub tools can name a pull request")
			} else {
				require.Error(t, jsonschema.Validate(read, destination), "tools use their assigned conversation")
			}
			require.NotNil(t, definition.Capabilities.Settings)
			settingsSchema, err := json.Marshal(definition.Capabilities.Settings.InputSchema)
			require.NoError(t, err)
			require.NoError(t, jsonschema.Validate(settingsSchema, json.RawMessage(`{}`)))
			require.Error(t, jsonschema.Validate(settingsSchema, json.RawMessage(`{"unexpected":true}`)))
			require.NotNil(t, definition.Capabilities.Subscription)
			conversationSchema, err := json.Marshal(definition.Capabilities.Subscription.ConversationSchema)
			require.NoError(t, err)
			require.NoError(t, jsonschema.Validate(conversationSchema, destination))
			if integrationdefinition.Kind(definition.IntegrationKind) != integrationdefinition.GitHubPR {
				channel := "C123"
				if integrationdefinition.Kind(definition.IntegrationKind) == integrationdefinition.DiscordThread {
					channel = "123"
				}
				require.NoError(t, jsonschema.Validate(conversationSchema,
					json.RawMessage(`{"channel_id":"`+channel+`"}`)), "whole-channel addresses remain supported")
			}
			require.Error(t, jsonschema.Validate(conversationSchema, json.RawMessage(`{}`)))
			capabilities, err := json.Marshal(definition.Capabilities)
			require.NoError(t, err)
			var serialized map[string]any
			require.NoError(t, json.Unmarshal(capabilities, &serialized))
			require.Equal(t, map[string]any{"conversation_schema": definition.Capabilities.Subscription.ConversationSchema},
				serialized["subscription"])
			if integrationdefinition.Kind(definition.IntegrationKind) == integrationdefinition.GitHubPR {
				require.Nil(t, definition.Capabilities.InteractionHandler)
				require.Nil(t, definition.Capabilities.Schedule)
				return
			}
			require.NotNil(t, definition.Capabilities.Schedule)
			scheduleSchema, err := json.Marshal(definition.Capabilities.Schedule.InputSchema)
			require.NoError(t, err)
			channel := "C123"
			if integrationdefinition.Kind(definition.IntegrationKind) == integrationdefinition.DiscordThread {
				channel = "123"
			}
			settings, err := json.Marshal(map[string]string{
				"agent_profile_id": "aprf_aaaaaaaaaaaaaaaaaaaaaaaaaa", "channel_id": channel,
				"opening_message_template": "Daily", "message_template": "Prepare the report.",
			})
			require.NoError(t, err)
			require.NoError(t, jsonschema.Validate(scheduleSchema, settings))
			require.Error(t, jsonschema.Validate(scheduleSchema, json.RawMessage(`{}`)))
			handler := definition.Capabilities.InteractionHandler
			require.NotNil(t, handler)
			schema, err := json.Marshal(handler.InputSchema)
			require.NoError(t, err)
			require.NoError(t, jsonschema.Validate(schema, json.RawMessage(`{}`)))
			require.Error(t, jsonschema.Validate(schema, destination), "handlers use the agent's assigned conversation")
			require.Error(t, jsonschema.Validate(schema, json.RawMessage(`{"unexpected":true}`)))
		})
	}
}
