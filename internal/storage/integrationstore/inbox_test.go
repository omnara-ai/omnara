package integrationstore

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestInboxRetentionRejectsInvalidPolicyBeforeDatabaseAccess(t *testing.T) {
	t.Parallel()
	for _, retention := range []time.Duration{-time.Hour, 0, time.Nanosecond, time.Second - 1} {
		_, err := (&Store{}).CleanupTerminalIntegrationInbox(t.Context(), retention, 100)
		require.Error(t, err, "accepted invalid retention %s", retention)
	}
	for _, limit := range []int{-1, 0, IntegrationInboxMaxBatch + 1} {
		_, err := (&Store{}).CleanupTerminalIntegrationInbox(t.Context(), time.Hour, limit)
		require.Error(t, err, "accepted completed cleanup limit %d", limit)
		_, err = (&Store{}).CleanupDeletedIntegrationInbox(t.Context(), limit)
		require.Error(t, err, "accepted deleted cleanup limit %d", limit)
	}
}

func TestInboxReceiptBounds(t *testing.T) {
	valid := VerifiedIntegrationReceipt{
		ProjectID: uuid.New(), IntegrationID: uuid.New(), ReceiptKey: "event:1", Payload: []byte{0, 255, 1},
	}
	require.NoError(t, validateIntegrationReceipt(valid))
	for _, mutate := range []func(*VerifiedIntegrationReceipt){
		func(v *VerifiedIntegrationReceipt) { v.ProjectID = uuid.Nil },
		func(v *VerifiedIntegrationReceipt) { v.IntegrationID = uuid.Nil },
		func(v *VerifiedIntegrationReceipt) { v.ReceiptKey = "  " },
		func(v *VerifiedIntegrationReceipt) { v.ReceiptKey = "bad\x00key" },
		func(v *VerifiedIntegrationReceipt) { v.ReceiptKey = string([]byte{255}) },
		func(v *VerifiedIntegrationReceipt) {
			v.ReceiptKey = strings.Repeat("x", IntegrationInboxMaxReceiptKeyBytes+1)
		},
		func(v *VerifiedIntegrationReceipt) { v.Payload = nil },
		func(v *VerifiedIntegrationReceipt) { v.Payload = make([]byte, IntegrationInboxMaxPayloadBytes+1) },
	} {
		value := valid
		mutate(&value)
		require.ErrorIs(t, validateIntegrationReceipt(value), storeerr.ErrInvalidRequest, "invalid receipt error")
	}
	valid.Payload = make([]byte, IntegrationInboxMaxPayloadBytes)
	valid.ReceiptKey = strings.Repeat("x", IntegrationInboxMaxReceiptKeyBytes)
	require.NoError(t, validateIntegrationReceipt(valid))
}

func TestInboxLaunchClaimRequiresReceiptIntegration(t *testing.T) {
	integrationID := uuid.New()
	claim := InboxLaunchClaim{
		IntegrationID: integrationID, Address: ConversationAddress{Kind: "thread", Ref: "C123:1.2"}, LaunchKey: "default",
	}
	raw, err := json.Marshal(map[string]any{"launch_claim": claim})
	require.NoError(t, err)
	recipients := map[string]json.RawMessage{"one": raw}
	identities, err := inboxLaunchIdentities(recipients, integrationID)
	require.NoError(t, err)
	if len(identities) != 1 || !identities[integrationLaunchIdentity{
		IntegrationID: integrationID, Address: claim.Address,
	}][claim.LaunchKey] {
		t.Fatalf("frozen recipient claim missing: %v", identities)
	}
	_, err = inboxLaunchIdentities(recipients, uuid.New())
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "another integration's claim accepted")
	recipients["two"] = raw
	_, err = inboxLaunchIdentities(recipients, integrationID)
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "duplicate launch key accepted")
	_, _, err = ensureIntegrationProfileChoiceTx(t.Context(), nil, IntegrationInboxRecord{IntegrationID: integrationID},
		EnsureIntegrationProfileChoiceInput{IntegrationID: uuid.New()})
	require.ErrorIs(t, err, storeerr.ErrUnauthorized, "another integration's chooser accepted: %v", err)
}

func TestIntegrationRuntimeRequiresPositiveSetupRevision(t *testing.T) {
	valid := IntegrationRuntimeRevision{
		ProjectID: uuid.New(), IntegrationID: uuid.New(), SetupRevision: 1, CredentialVersionID: uuid.New(),
	}
	require.NoError(t, valid.validate())
	for _, revision := range []int64{-1, 0} {
		invalid := valid
		invalid.SetupRevision = revision
		require.ErrorIs(t, invalid.validate(), storeerr.ErrInvalidRequest, "invalid setup revision %d", revision)
	}
}

func TestInboxPlanShapeAndBounds(t *testing.T) {
	for _, raw := range []string{
		`{"recipients":{}}`, `{"message":{},"recipients":{"one":{"agent_id":"pinned"},"two":{"config_id":"pinned"}}}`,
	} {
		_, err := inboxRecipients(json.RawMessage(raw))
		require.NoError(t, err, "valid plan %s", raw)
	}
	for _, raw := range []string{
		"", `null`, `[]`, `{"one":null}`, `{"one":[]}`, `{" ":{}}`, `{} {}`,
		`{"one":{"launch_claim":{"launch_key":"scheduled"}}}`,
		`{"recipients":{"one":{}}}`, `{"message":{},"recipients":{"one":null}}`,
		`{"one":{"data":"` + strings.Repeat("x", IntegrationInboxMaxPlanBytes) + `"}}`,
	} {
		_, err := inboxRecipients(json.RawMessage(raw))
		require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "invalid plan accepted: %v", err)
	}
}

func TestInboxErrorAlwaysBoundedAndStorable(t *testing.T) {
	for _, raw := range []string{
		"", " \x00 ", string([]byte{255}), strings.Repeat("🙂", IntegrationInboxMaxErrorBytes),
		strings.Repeat("x", IntegrationInboxMaxErrorBytes-1) + "🙂",
	} {
		got := boundedInboxError(raw)
		if got == "" || len(got) > IntegrationInboxMaxErrorBytes || !utf8.ValidString(got) || strings.ContainsRune(got, 0) {
			t.Fatalf("invalid stored diagnostic of length %d", len(got))
		}
	}
}
