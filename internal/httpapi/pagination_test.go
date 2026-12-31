package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/stretchr/testify/require"
)

const testCursorPublicID = "agt_aaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestParseOpenAPIPageParamsDefaults(t *testing.T) {
	limit, after, err := parseOpenAPIPageParams(nil, nil, publicid.KindAgent)
	require.NoError(t, err, "parse default page params")
	require.Equal(t, defaultPageLimit, limit, "default limit")
	require.False(t, after.Set, "expected unset cursor for first page, got %+v", after)
}

func TestParseOpenAPIPageParamsBounds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limit   openapi.PageLimit
		wantErr error
		want    int
	}{
		{name: "explicit min", limit: 1, want: 1},
		{name: "explicit max", limit: 100, want: 100},
		{name: "zero", limit: 0, wantErr: errInvalidLimit},
		{name: "negative", limit: -1, wantErr: errInvalidLimit},
		{name: "over max", limit: 101, wantErr: errInvalidLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit, _, err := parseOpenAPIPageParams(&tc.limit, nil, publicid.KindAgent)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr, "err = %v, want %v", err, tc.wantErr)
				return
			}
			require.NoError(t, err, "unexpected err")
			require.Equal(t, tc.want, limit, "limit")
		})
	}
}

func TestParseOpenAPIPageParamsCursorMalformed(t *testing.T) {
	token, err := listing.EncodeKeysetToken(time.Date(2026, 6, 22, 8, 30, 15, 0, time.UTC), testCursorPublicID, "")
	require.NoError(t, err, "encode cursor")
	for _, tc := range []struct {
		name  string
		token string
	}{{name: "not base64", token: "!!!not-base64!!!"}, {name: "wrong kind", token: token}} {
		t.Run(tc.name, func(t *testing.T) {
			cursor := tc.token
			_, _, err := parseOpenAPIPageParams(nil, &cursor, publicid.KindUser)
			require.ErrorIs(t, err, errMalformedCursor, "err")
		})
	}
}

func TestEncodeNextCursorTerminalPage(t *testing.T) {
	token, err := encodeNextCursor(false, time.Now(), publicid.KindAgent, uuid.New())
	require.NoError(t, err, "encode next cursor")
	require.Nil(t, token, "expected nil next_cursor on the terminal page")

	token, _ = encodeNextCursor(true, time.Now(), publicid.KindAgent, uuid.Nil)
	require.Nil(t, token, "expected nil next_cursor for an empty page")
}

func TestEncodeNextCursorRoundTrip(t *testing.T) {
	rawID := uuid.New()
	createdAt := time.Date(2026, 6, 22, 8, 30, 15, 0, time.UTC)

	token, err := encodeNextCursor(true, createdAt, publicid.KindAgentProfile, rawID)
	require.NoError(t, err, "encode next cursor")
	require.NotNil(t, token, "expected next_cursor when a further page exists")

	cursor := *token
	_, after, err := parseOpenAPIPageParams(nil, &cursor, publicid.KindAgentProfile)
	require.NoError(t, err, "decode round-trip cursor")
	require.True(t, after.Set, "expected cursor to be set")
	require.Equal(t, rawID, after.ID, "round-trip keyset %s) %s)", after.CreatedAt, createdAt)
	require.True(t, after.CreatedAt.Equal(createdAt), "round-trip keyset %s) %s)", after.CreatedAt, createdAt)
}

func TestAgentInputQueueCursorRoundTrip(t *testing.T) {
	rawID := uuid.New()
	queuedAt := time.Date(2026, 6, 22, 8, 30, 15, 123456789, time.UTC)
	publicID, err := publicid.Encode(publicid.KindAgentInput, rawID)
	require.NoError(t, err, "encode public id")
	token, err := encodeAgentInputQueueCursor(agentInputQueueCursor{
		DeliveryMode: string(executionstore.DeliveryModeSteering),
		InputRank:    1536,
		QueuedAt:     queuedAt,
		ID:           publicID,
	})
	require.NoError(t, err, "encode queue cursor")

	cursor := token
	limit, after, err := parseAgentInputQueuePageParams(nil, &cursor)
	require.NoError(t, err, "parse queue cursor")
	require.Equal(t, defaultPageLimit, limit, "limit")
	require.True(t, after.Set, "expected queue cursor to be set")
	require.Equal(t, executionstore.DeliveryModeSteering, after.DeliveryMode, "delivery mode")
	require.Equal(t, int64(1536), after.InputRank, "input rank")
	require.True(t, after.QueuedAt.Equal(queuedAt), "queued_at = %s, want %s", after.QueuedAt, queuedAt)
	require.Equal(t, rawID, after.ID, "id")
}

func TestAgentInputQueueCursorDefaultsLegacyCursorToQueued(t *testing.T) {
	publicID, err := publicid.Encode(publicid.KindAgentInput, uuid.New())
	require.NoError(t, err, "encode public id")
	payload, err := json.Marshal(map[string]any{
		"input_rank": 1024,
		"queued_at":  time.Date(2026, 6, 22, 8, 30, 15, 0, time.UTC),
		"id":         publicID,
	})
	require.NoError(t, err, "encode legacy queue cursor")
	token := base64.RawURLEncoding.EncodeToString(payload)
	_, after, err := parseAgentInputQueuePageParams(nil, &token)
	require.NoError(t, err, "parse legacy queue cursor")
	require.Equal(t, executionstore.DeliveryModeQueued, after.DeliveryMode, "delivery mode")
}

func TestAgentInputQueueCursorRejectsInvalidDeliveryMode(t *testing.T) {
	publicID, err := publicid.Encode(publicid.KindAgentInput, uuid.New())
	require.NoError(t, err, "encode public id")
	payload, err := json.Marshal(map[string]any{
		"delivery_mode": "immediate",
		"input_rank":    1024,
		"queued_at":     time.Date(2026, 6, 22, 8, 30, 15, 0, time.UTC),
		"id":            publicID,
	})
	require.NoError(t, err, "encode queue cursor")
	token := base64.RawURLEncoding.EncodeToString(payload)
	_, _, err = parseAgentInputQueuePageParams(nil, &token)
	require.ErrorIs(t, err, errMalformedCursor, "err")
}

func TestAgentInputQueueCursorRejectsInvalidRank(t *testing.T) {
	publicID, err := publicid.Encode(publicid.KindAgentInput, uuid.New())
	require.NoError(t, err, "encode public id")
	for _, test := range []struct {
		name string
		rank any
	}{
		{name: "missing", rank: nil},
		{name: "string", rank: "1024"},
		{name: "zero", rank: 0},
		{name: "negative", rank: -1},
		{name: "fraction", rank: 1.5},
		{name: "overflow", rank: json.Number("9223372036854775808")},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{
				"input_rank": test.rank,
				"queued_at":  time.Date(2026, 6, 22, 8, 30, 15, 0, time.UTC),
				"id":         publicID,
			})
			require.NoError(t, err, "encode queue cursor payload")
			token := base64.RawURLEncoding.EncodeToString(payload)
			_, _, err = parseAgentInputQueuePageParams(nil, &token)
			require.ErrorIs(t, err, errMalformedCursor, "err")
		})
	}
}

func TestAgentInputQueueCursorRejectsOversizedToken(t *testing.T) {
	cursor := strings.Repeat("a", maxCursorTokenLength+1)
	_, _, err := parseAgentInputQueuePageParams(nil, &cursor)
	require.ErrorIs(t, err, errMalformedCursor, "err = %v, want errMalformedCursor", err)
}

func TestEncodeNextAgentInputQueueCursorTerminalPage(t *testing.T) {
	token, err := encodeNextAgentInputQueueCursor(false, executionstore.AgentInputRecord{
		ID:        uuid.New(),
		InputRank: 1024,
		QueuedAt:  time.Now(),
	})
	require.NoError(t, err, "encode next queue cursor")
	require.Nil(t, token, "expected nil next_cursor on the terminal page")

	token, err = encodeNextAgentInputQueueCursor(true, executionstore.AgentInputRecord{})
	require.NoError(t, err, "encode next queue cursor")
	require.Nil(t, token, "expected nil next_cursor for an empty page")
}

func TestPositionCursorRoundTrip(t *testing.T) {
	t.Parallel()
	token, err := encodePositionCursor(true, 7, "agent_profile_versions:aprf_a")
	require.NoError(t, err)
	require.NotNil(t, token)
	cursor := *token
	before, err := decodePositionCursor(&cursor, "agent_profile_versions:aprf_a")
	require.NoError(t, err)
	require.Equal(t, int64(7), before)

	_, err = decodePositionCursor(&cursor, "agent_profile_versions:aprf_b")
	require.ErrorContains(t, err, "different list", "a cursor must not page another list")
}

func TestPositionCursorEndsAtFirstPosition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		hasMore bool
		before  int64
	}{
		{name: "last page", hasMore: false, before: 5},
		{name: "nothing older than the first position", hasMore: true, before: 1},
		{name: "empty page", hasMore: true, before: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			token, err := encodePositionCursor(tc.hasMore, tc.before, "scope")
			require.NoError(t, err)
			require.Nil(t, token)
		})
	}
}

func TestDecodePositionCursorRejectsMalformedTokens(t *testing.T) {
	t.Parallel()
	encode := func(payload string) string { return base64.RawURLEncoding.EncodeToString([]byte(payload)) }
	none, err := decodePositionCursor(nil, "scope")
	require.NoError(t, err)
	require.Zero(t, none, "a missing cursor starts at the newest position")
	empty := openapi.PageCursor("")
	none, err = decodePositionCursor(&empty, "scope")
	require.NoError(t, err)
	require.Zero(t, none)

	for name, raw := range map[string]string{
		"not base64":       "%%%",
		"not json":         encode("nope"),
		"zero position":    encode(`{"before":0,"scope":"scope"}`),
		"first position":   encode(`{"before":1,"scope":"scope"}`),
		"negative":         encode(`{"before":-4,"scope":"scope"}`),
		"over int32":       encode(`{"before":2147483648,"scope":"scope"}`),
		"too long":         strings.Repeat("a", maxCursorTokenLength+1),
		"fractional value": encode(`{"before":2.5,"scope":"scope"}`),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cursor := raw
			_, err := decodePositionCursor(&cursor, "scope")
			require.ErrorIs(t, err, errMalformedCursor)
		})
	}
}
