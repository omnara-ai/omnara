package integration

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/integration/github"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type githubFeedbackFixture struct {
	mu               sync.Mutex
	integration      integrationstore.IntegrationRecord
	version          uuid.UUID
	payload          secrets.Payload
	revoked          bool
	beforePR         func()
	requests         []string
	posts            []string
	postCode         int
	repoID           int64
	permission       string
	permissionUserID int64
}

func (f *githubFeedbackFixture) GetIntegration(_ context.Context, projectID, integrationID uuid.UUID) (
	integrationstore.IntegrationRecord, error,
) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if projectID != f.integration.ProjectID || integrationID != f.integration.ID {
		return integrationstore.IntegrationRecord{}, storeerr.ErrUnauthorized
	}
	return f.integration, nil
}

func (*githubFeedbackFixture) MarkGitHubCheckRun(
	context.Context, uuid.UUID, uuid.UUID, uuid.UUID, integrationstore.ConversationAddress, bool,
) error {
	return nil
}

func (f *githubFeedbackFixture) ReadProjectAvailableSecretPayload(_ context.Context,
	input secretstore.ReadProjectAvailableSecretPayloadInput,
) (secretstore.SecretPayloadRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if input.ProjectID != f.integration.ProjectID || input.OrgID != f.integration.OrgID ||
		input.SecretID != f.integration.CredentialSecretID || input.Kind != secrets.KindGitHubAppCredentials || f.revoked {
		return secretstore.SecretPayloadRecord{}, storeerr.ErrUnauthorized
	}
	return secretstore.SecretPayloadRecord{CurrentVersionID: f.version, Payload: f.payload}, nil
}

func (f *githubFeedbackFixture) GetProjectAvailableSecret(_ context.Context, orgID, projectID, secretID uuid.UUID) (
	secretstore.ProjectSecretAccessRecord, error,
) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if projectID != f.integration.ProjectID || orgID != f.integration.OrgID ||
		secretID != f.integration.CredentialSecretID || f.revoked {
		return secretstore.ProjectSecretAccessRecord{}, storeerr.ErrUnauthorized
	}
	return secretstore.ProjectSecretAccessRecord{Secret: secretstore.SecretRecord{
		Kind: secrets.KindGitHubAppCredentials, CurrentVersionID: f.version,
	}}, nil
}

func newGitHubFeedbackFixture(t *testing.T) (*githubFeedbackFixture, *GitHubIntegrationInboxProvider) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	privateKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	f := &githubFeedbackFixture{
		integration: githubEventIntegration(), version: uuid.New(), repoID: 1001,
		permission: "write", permissionUserID: 71,
		payload: secrets.Payload{
			secrets.KeyAppID: "123", secrets.KeyPrivateKey: string(privateKey), secrets.KeyWebhookSecret: "webhook-secret",
		}}
	f.integration.OrgID, f.integration.CredentialSecretID, f.integration.SetupRevision = uuid.New(), uuid.New(), 3
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/app/installations/456/access_tokens" {
			assert.Equal(t, http.MethodPost, r.Method)
			parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
			if assert.Len(t, parts, 3) {
				claims, err := base64.RawURLEncoding.DecodeString(parts[1])
				assert.NoError(t, err)
				var decoded struct {
					Issuer string `json:"iss"`
				}
				assert.NoError(t, json.Unmarshal(claims, &decoded))
				assert.Equal(t, "123", decoded.Issuer)
			}
			var grant struct {
				Repositories []int64           `json:"repository_ids"`
				Permissions  map[string]string `json:"permissions"`
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&grant))
			assert.Equal(t, []int64{1001}, grant.Repositories)
			assert.Contains(t, []string{"read", "write"}, grant.Permissions["pull_requests"])
			assert.Len(t, grant.Permissions, 2)
			assert.Equal(t, "read", grant.Permissions["metadata"])
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"token": "scoped-token", "expires_at": time.Now().Add(time.Hour),
			}))
			return
		}
		assert.Equal(t, "Bearer scoped-token", r.Header.Get("Authorization"))
		repo := github.Repository{ID: f.repoID, Name: "repository", Owner: github.User{Login: "owner"}}
		var response any
		switch r.URL.Path {
		case "/repos/owner/repository/collaborators/human/permission":
			response = map[string]any{
				"permission": f.permission, "user": map[string]any{"id": f.permissionUserID, "login": "human"},
			}
		case "/installation/repositories":
			response = map[string]any{"total_count": 1, "repositories": []github.Repository{repo}}
		case "/repos/owner/repository/pulls/42":
			if f.beforePR != nil {
				f.beforePR()
			}
			response = github.PullRequest{ID: 2001, Number: 42, Base: github.Branch{Repo: &repo}}
		case "/repos/owner/repository/pulls/comments/3001", "/repos/owner/repository/pulls/comments/3000":
			comment := github.ReviewComment{DiscussionComment: github.DiscussionComment{ID: 3000},
				PullRequestURL: "http://" + r.Host + "/repos/owner/repository/pulls/42"}
			if strings.HasSuffix(r.URL.Path, "/3001") {
				comment.ID, comment.InReplyToID = 3001, 3000
			}
			response = comment
		case "/repos/owner/repository/issues/42/comments", "/repos/owner/repository/pulls/42/comments/3000/replies":
			assert.Equal(t, http.MethodPost, r.Method)
			f.posts = append(f.posts, r.URL.Path)
			var body map[string]string
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, map[string]string{"body": inboxFailureMessage}, body)
			if f.postCode != 0 {
				w.WriteHeader(f.postCode)
				return
			}
			response = map[string]int{"id": 9001}
		default:
			t.Errorf("unexpected GitHub feedback request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		assert.NoError(t, json.NewEncoder(w).Encode(response))
	}))
	t.Cleanup(server.Close)
	provider := NewGitHubIntegrationInboxProvider(github.Config{HTTPClient: server.Client(), APIURL: server.URL}, f, f)
	return f, provider
}

func TestGitHubNotifyInboxFailureHumanSources(t *testing.T) {
	t.Parallel()
	for _, eventType := range []string{"issue_comment", "pull_request_review_comment", "pull_request_review"} {
		for _, source := range []string{"unplanned mention", "planned followup"} {
			t.Run(eventType+"/"+source, func(t *testing.T) {
				t.Parallel()
				f, p := newGitHubFeedbackFixture(t)
				event := githubEventFixture(eventType)
				if source == "planned followup" {
					if event.Comment != nil {
						event.Comment.Body = "ordinary follow-up"
					} else {
						event.Review.Body = "ordinary follow-up"
					}
				}
				receipt := feedbackReceipt(f.integration, githubEventJSON(t, event))
				if source == "planned followup" {
					normalized, ok, err := NormalizeGitHubIntegrationEvent(f.integration, receipt.Payload)
					require.NoError(t, err)
					require.True(t, ok)
					require.False(t, normalized.Event.Mentioned)
					receipt.Plan = feedbackPlan(t, normalized.Event.Scope)
				}
				require.NoError(t, p.NotifyInboxFailure(t.Context(), f.integration, receipt, inboxFailureMessage))
				f.mu.Lock()
				defer f.mu.Unlock()
				want := "/repos/owner/repository/issues/42/comments"
				if eventType == "pull_request_review_comment" {
					want = "/repos/owner/repository/pulls/42/comments/3000/replies"
				}
				require.Equal(t, []string{want}, f.posts)
			})
		}
	}
}

func TestGitHubAcknowledgementSkipsEventsWithoutComments(t *testing.T) {
	for _, eventType := range []string{"pull_request", "pull_request_review"} {
		t.Run(eventType, func(t *testing.T) {
			p := GitHubIntegrationInboxProvider{}
			require.NoError(t, p.acknowledge(t.Context(), githubEventIntegration(),
				githubEventJSON(t, githubEventFixture(eventType))))
		})
	}
}

func TestGitHubAcknowledgementRechecksCredentialAccess(t *testing.T) {
	f, p := newGitHubFeedbackFixture(t)
	f.beforePR = func() { f.revoked = true }
	err := p.acknowledge(t.Context(), f.integration, githubEventJSON(t, githubEventFixture("issue_comment")))
	require.ErrorIs(t, err, storeerr.ErrUnauthorized)
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(t, f.requests)
	for _, request := range f.requests {
		require.NotContains(t, request, "/reactions")
	}
}

func TestGitHubNotifyInboxFailureSkipsUnplannedHumanComments(t *testing.T) {
	integration := githubEventIntegration()
	p := GitHubIntegrationInboxProvider{}
	for _, eventType := range []string{"issue_comment", "pull_request_review_comment", "pull_request_review"} {
		t.Run(eventType, func(t *testing.T) {
			event := githubEventFixture(eventType)
			if event.Comment != nil {
				event.Comment.Body = "ordinary follow-up"
			} else {
				event.Review.Body = "ordinary follow-up"
			}
			receipt := feedbackReceipt(integration, githubEventJSON(t, event))
			require.NoError(t, p.NotifyInboxFailure(t.Context(), integration, receipt, inboxFailureMessage))
		})
	}
}

func TestGitHubNotifyInboxFailureSkipsAutomaticAndBotEvents(t *testing.T) {
	integration := githubEventIntegration()
	p := GitHubIntegrationInboxProvider{}
	for _, action := range []string{"opened", "synchronize"} {
		event := githubEventFixture("pull_request")
		event.Action, event.Before, event.After = action, strings.Repeat("a", 40), strings.Repeat("b", 40)
		receipt := feedbackReceipt(integration, githubEventJSON(t, event))
		require.NoError(t, p.NotifyInboxFailure(t.Context(), integration, receipt, inboxFailureMessage))
		normalized, ok, err := NormalizeGitHubIntegrationEvent(integration, receipt.Payload)
		require.NoError(t, err)
		require.True(t, ok)
		receipt.Plan = feedbackPlan(t, normalized.Event.Scope)
		require.NoError(t, p.NotifyInboxFailure(t.Context(), integration, receipt, inboxFailureMessage))
	}
	event := githubEventFixture("issue_comment")
	event.Comment.User.Type = "Bot"
	require.NoError(t, p.NotifyInboxFailure(t.Context(), integration,
		feedbackReceipt(integration, githubEventJSON(t, event)), inboxFailureMessage))
}

func TestGitHubNotifyInboxFailureAuthorityAndScope(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"revision", "credential version", "revoked", "wrong App", "wrong repository"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			f, p := newGitHubFeedbackFixture(t)
			integration := f.integration
			switch change {
			case "wrong App":
				f.payload[secrets.KeyAppID] = "999"
			case "wrong repository":
				f.repoID = 999
			default:
				f.beforePR = func() {
					switch change {
					case "revision":
						f.integration.SetupRevision++
					case "credential version":
						f.version = uuid.New()
					default:
						f.revoked = true
					}
				}
			}
			err := p.NotifyInboxFailure(t.Context(), integration,
				feedbackReceipt(integration, githubEventJSON(t, githubEventFixture("issue_comment"))), inboxFailureMessage)
			require.Error(t, err)
			f.mu.Lock()
			defer f.mu.Unlock()
			require.Empty(t, f.posts)
			if change == "wrong App" {
				require.Empty(t, f.requests)
			}
		})
	}
}

func TestGitHubNotifyInboxFailureDoesNotRetryUnknownSend(t *testing.T) {
	f, p := newGitHubFeedbackFixture(t)
	f.postCode = http.StatusServiceUnavailable
	err := p.NotifyInboxFailure(t.Context(), f.integration,
		feedbackReceipt(f.integration, githubEventJSON(t, githubEventFixture("issue_comment"))), inboxFailureMessage)
	var apiErr *github.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, github.DeliveryUnknown, apiErr.Code)
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(t, f.posts, 1)
}

func TestGitHubWriteAccessGatesInputsAndFailureMessages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		permission string
		allowed    bool
	}{{"none", false}, {"read", false}, {"write", true}, {"admin", true}} {
		t.Run(tc.permission, func(t *testing.T) {
			t.Parallel()
			f, p := newGitHubFeedbackFixture(t)
			f.permission = tc.permission
			f.integration.Settings = json.RawMessage(`{}`)
			for _, kind := range []string{"issue_comment", "pull_request_review_comment", "pull_request_review"} {
				event := githubEventFixture(kind)
				raw := githubEventJSON(t, event)
				expanded, err := p.ExpandRouted(t.Context(), f.integration, raw,
					func(IntegrationEvent) (bool, error) { return true, nil })
				require.NoError(t, err)
				require.Equal(t, tc.allowed, expanded.Event != nil)
				f.posts = nil
				receipt := feedbackReceipt(f.integration, raw)
				require.NoError(t, p.NotifyInboxFailure(t.Context(), f.integration, receipt, inboxFailureMessage))
				require.Equal(t, tc.allowed, len(f.posts) == 1)
			}
			for _, action := range []string{"opened", "synchronize"} {
				f.requests = nil
				event := githubEventFixture("pull_request")
				event.Action = action
				event.Before = strings.Repeat("a", 40)
				event.After = event.PullRequest.Head.SHA
				expanded, err := p.Expand(t.Context(), f.integration, githubEventJSON(t, event))
				require.NoError(t, err)
				if action == "opened" {
					require.Equal(t, tc.allowed, expanded.Event != nil, "PR launches require writer access")
					require.NotEmpty(t, f.requests)
				} else {
					require.NotNil(t, expanded.Event, "commits on a subscribed PR remain deliverable")
					require.Empty(t, f.requests)
				}
			}
		})
	}
}

func TestGitHubRoutingPrecedesProviderAccess(t *testing.T) {
	for _, kind := range []string{
		"issue_comment", "pull_request_review_comment", "pull_request_review", "pull_request",
	} {
		t.Run(kind, func(t *testing.T) {
			raw := githubEventJSON(t, githubEventFixture(kind))
			provider := GitHubIntegrationInboxProvider{}
			called := false
			expansion, err := provider.ExpandRouted(t.Context(), githubEventIntegration(), raw,
				func(event IntegrationEvent) (bool, error) {
					called = true
					require.Equal(t, int64(1001), event.Event.Scope.GitHub.RepositoryID)
					return false, nil
				})
			require.NoError(t, err)
			require.True(t, called)
			require.Nil(t, expansion.Event)
			unavailable := errors.New("routing unavailable")
			_, err = provider.ExpandRouted(t.Context(), githubEventIntegration(), raw,
				func(IntegrationEvent) (bool, error) { return false, unavailable })
			require.ErrorIs(t, err, unavailable)
		})
	}
}

func TestGitHubPlannedFailureDoesNotRepeatSenderPermissionRead(t *testing.T) {
	f, provider := newGitHubFeedbackFixture(t)
	raw := githubEventJSON(t, githubEventFixture("issue_comment"))
	event, ok, err := NormalizeGitHubIntegrationEvent(f.integration, raw)
	require.NoError(t, err)
	require.True(t, ok)
	receipt := feedbackReceipt(f.integration, raw)
	receipt.Plan = feedbackPlan(t, event.Event.Scope)
	require.NoError(t, provider.NotifyInboxFailure(t.Context(), f.integration, receipt, inboxFailureMessage))
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(t, f.posts, 1)
	for _, request := range f.requests {
		require.NotContains(t, request, "/permission")
	}
}
