//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestSteeringPreservesEveryUnansweredOpeningInput(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		createContext bool
	}{{name: "worker_crashes_before_context"}, {name: "retrying_context", createContext: true}} {

		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newProcessDaemonFixture(t, ctx, "unanswered_openings_"+test.name)
			base := fixture.Now.Add(time.Minute)
			require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
				fixture.Lock.ID), "release fixture runtime")

			firstInput := createUnansweredOpeningInput(t, ctx, fixture, "first unanswered input",
				executionstore.DeliveryModeQueued, test.name+"-first", base)
			firstWork, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
			if err != nil || !found || firstWork.Kind != executionstore.AgentWorkModel ||
				!claimedOpeningInputIDsEqual(firstWork, firstInput.ID) {
				t.Fatalf("first claim found=%v work=%+v err=%v", found, firstWork, err)
			}

			var firstContextID uuid.UUID
			if test.createContext {
				claim := claimTestNormalModelCallForWork(t, ctx, fixture, firstWork, base.Add(2*time.Second))
				firstContextID = claim.Context.ID
				retryAt := base.Add(time.Hour)
				_, err := fixture.Store.Execution().RecordRetryableModelCallFailure(
					ctx,
					executionstore.RecordRecoverableModelCallFailureInput{
						ProjectID:          testProjectID,
						AgentID:            fixture.AgentID,
						ModelCallContextID: claim.Context.ID,
						RuntimeLockID:      firstWork.RuntimeLock.ID,
						ErrorKind:          "transient",
						ErrorCode:          "provider_unavailable",
						ErrorMessage:       "provider is temporarily unavailable",
						RetryDelay:         retryAt.Sub(base.Add(3 * time.Second)),
					},
				)
				require.NoError(t, err, "record retryable failure")
			}
			require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, fixture.AgentID,
				firstWork.RuntimeLock.ID), "release first worker runtime")

			steeringInput := createUnansweredOpeningInput(t, ctx, fixture, "steer to the new destination",
				executionstore.DeliveryModeSteering, test.name+"-steering", base.Add(4*time.Second))
			nextWork, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
			if err != nil || !found || nextWork.Kind != executionstore.AgentWorkModel {
				t.Fatalf("steered claim found=%v work=%+v err=%v", found, nextWork, err)
			}
			require.True(t, claimedOpeningInputIDsEqual(nextWork, firstInput.ID, steeringInput.ID),
				"steered opening inputs = %v, want both unanswered inputs [%s %s]", nextWork.Model.InputIDs, firstInput.ID,
				steeringInput.ID)
			require.NotEqual(t, firstWork.Model.TurnID, nextWork.Model.TurnID, "steering reused turn")

			newClaim := claimTestNormalModelCallForWork(t, ctx, fixture, nextWork, base.Add(6*time.Second))
			require.Equal(t, 1, newClaim.Context.AttemptNumber, "steered context attempt")
			if firstContextID != uuid.Nil {
				firstContext, found, err := fixture.Store.Execution().GetModelCallContext(ctx, testProjectID,
					fixture.AgentID, firstContextID)
				require.NoError(t, err, "prior retry context = %+v", firstContext)
				require.True(t, found, "prior retry context = %+v", firstContext)
				require.Equal(t, executionstore.ModelCallContextFailed, firstContext.State, "prior retry context = %+v",
					firstContext)
				require.Equal(t, executionstore.ModelCallRecoveryRetry, firstContext.RecoveryKind, "prior retry context = %+v",
					firstContext)
			}
		})
	}
}

func createUnansweredOpeningInput(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	text string,
	deliveryMode executionstore.AgentInputDeliveryMode,
	idempotencyKey string,
	now time.Time,
) executionstore.AgentInputRecord {
	t.Helper()
	input, _, _, err := fixture.Store.Execution().
		CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        fixture.AgentID,
			Actor:          mustOmnaraActorParams(t, fixture.UserID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":` + mustMarshalJSONString(t, text) + `}]`),
			DeliveryMode:   deliveryMode,
			IdempotencyKey: idempotencyKey,
		})
	require.NoError(t, err, "create %s", idempotencyKey)
	return input
}

func mustMarshalJSONString(t *testing.T, value string) string {
	t.Helper()
	body, err := json.Marshal(value)
	require.NoError(t, err, "marshal JSON string")
	return string(body)
}

func TestContinuationPreparesInheritedUnansweredOpenings(t *testing.T) {
	t.Parallel()
	for _, continuation := range []string{"tools", "max_tokens"} {
		t.Run("before_context/"+continuation, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newProcessDaemonFixture(t, ctx, "inherited_openings_before_context_"+continuation)
			require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, f.AgentID, f.Lock.ID))
			first := ownedInput(t, ctx, f, executionstore.DeliveryModeQueued, "first")
			work, found, err := f.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
			require.NoError(t, err)
			require.True(t, found)
			f.Lock = work.RuntimeLock
			require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, f.AgentID, f.Lock.ID))
			steering := ownedInput(t, ctx, f, executionstore.DeliveryModeSteering, "steering")
			work, found, err = f.Store.Execution().ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, []uuid.UUID{first.ID, steering.ID}, work.Model.InputIDs)
			f.Lock = work.RuntimeLock
			claim := ownedModelClaim(t, ctx, f, work)
			if continuation == "tools" {
				completeToolCallForContinuationSeedTest(t, ctx, f, work.Model.TurnID,
					claim.Context.ID, "inherited", f.Now)
			} else {
				slug := modelProviderSlugForContext(t, ctx, f.Store, testProjectID, f.AgentID, claim.Context.ID)
				_, err = f.Store.Execution().RecordModelOutputAndCompleteContext(ctx,
					executionstore.RecordModelOutputAndCompleteContextInput{
						ProjectID: testProjectID, AgentID: f.AgentID, RuntimeLockID: f.Lock.ID,
						ModelCallContextID: claim.Context.ID,
						ProviderResponse: modelenvelope.ResponseEnvelope{
							RequestedProviderModelSlug: slug, ServedProviderModelSlug: slug,
							APIFormat: modelprotocol.APIFormatOpenAIResponses, APIVariant: "default",
							Normalized: modelenvelope.ResponseNormalized{
								ID: "inherited_output", StopReason: modelenvelope.StopReasonMaxTokens,
							},
						},
					})
				require.NoError(t, err)
			}
			seed, found, err := f.Store.Execution().NextAgentModelWork(ctx, testProjectID, f.AgentID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, executionstore.ModelWorkContinue, seed.Kind)
			require.Equal(t, work.Model.InputIDs, seed.InputIDs)
			prepare := executionstore.PrepareNormalModelCallInput{
				ProjectID: testProjectID, AgentID: f.AgentID, RuntimeLockID: f.Lock.ID,
				OpeningInputIDs: seed.InputIDs, SourceModelCallContextID: seed.ModelCallContextID,
				SourceModelOutputID: seed.SourceModelOutputID,
			}
			prepared, err := f.Store.Execution().PrepareNormalModelCall(ctx, prepare)
			require.NoError(t, err)
			require.True(t, prepared.Claim.Claimed)
			require.Greater(t, prepared.Claim.Context.InputEventSequence, claim.Context.InputEventSequence)
			var ids []uuid.UUID
			require.NoError(t, f.Store.pool.QueryRow(ctx,
				`SELECT opening_input_ids FROM model_call_contexts WHERE id=$1`, prepared.Claim.Context.ID).
				Scan(&ids))
			require.Equal(t, []uuid.UUID{first.ID, steering.ID}, ids)

		})
	}
}
