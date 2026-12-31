package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/listing"
)

const (
	defaultPageLimit = 50
	maxPageLimit     = 100

	maxCursorTokenLength   = listing.MaxCursorTokenLength
	maxCursorPayloadLength = listing.MaxCursorPayloadLength
)

var errInvalidCursor = errors.New("invalid cursor")

var (
	errInvalidLimit    = errors.New("limit must be an integer between 1 and 100")
	errMalformedCursor = errors.New("cursor is malformed")
)

func parseOpenAPIPageParams(
	limitParam *openapi.PageLimit,
	cursorParam *openapi.PageCursor,
	kind publicid.Kind,
) (int, listing.KeysetCursor, error) {
	limit, err := parseOpenAPIPageLimit(limitParam)
	if err != nil {
		return 0, listing.KeysetCursor{}, err
	}
	var after listing.KeysetCursor
	if cursorParam != nil && *cursorParam != "" {
		cursor, err := listing.DecodeKeysetToken(*cursorParam, "")
		if err != nil {
			return 0, listing.KeysetCursor{}, errMalformedCursor
		}
		rawID, err := publicid.Decode(kind, cursor.ID)
		if err != nil {
			return 0, listing.KeysetCursor{}, errMalformedCursor
		}
		after = listing.KeysetCursor{Set: true, CreatedAt: cursor.CreatedAt, ID: rawID}
	}
	return limit, after, nil
}

func parseOpenAPIPageLimit(limitParam *openapi.PageLimit) (int, error) {
	limit := defaultPageLimit
	if limitParam != nil {
		parsed := int(*limitParam)
		if parsed < 1 || parsed > maxPageLimit {
			return 0, errInvalidLimit
		}
		limit = parsed
	}
	return limit, nil
}

func encodeNextCursor(
	hasMore bool,
	lastCreatedAt time.Time,
	kind publicid.Kind,
	lastID uuid.UUID,
) (cursor *string, err error) {
	if !hasMore || lastID == uuid.Nil {
		return
	}
	lastPublicID, err := publicID(kind, lastID)
	if err != nil {
		return nil, err
	}
	token, err := listing.EncodeKeysetToken(lastCreatedAt, lastPublicID, "")
	if err != nil {
		return nil, err
	}
	return &token, nil
}

func parseAgentInputQueuePageParams(
	limitParam *openapi.PageLimit,
	cursorParam *openapi.PageCursor,
) (int, executionstore.AgentInputQueueCursor, error) {
	limit, err := parseOpenAPIPageLimit(limitParam)
	if err != nil {
		return 0, executionstore.AgentInputQueueCursor{}, err
	}
	var after executionstore.AgentInputQueueCursor
	if cursorParam != nil && *cursorParam != "" {
		cursor, err := decodeAgentInputQueueCursor(*cursorParam)
		if err != nil {
			return 0, executionstore.AgentInputQueueCursor{}, errMalformedCursor
		}
		rawID, err := publicid.Decode(publicid.KindAgentInput, cursor.ID)
		if err != nil {
			return 0, executionstore.AgentInputQueueCursor{}, errMalformedCursor
		}
		after = executionstore.AgentInputQueueCursor{
			Set:          true,
			DeliveryMode: executionstore.AgentInputDeliveryMode(cursor.DeliveryMode),
			InputRank:    cursor.InputRank,
			QueuedAt:     cursor.QueuedAt,
			ScheduledFor: cursor.ScheduledFor,
			ID:           rawID,
		}
	}
	return limit, after, nil
}

func encodeNextAgentInputQueueCursor(hasMore bool, last executionstore.AgentInputRecord) (cursor *string, err error) {
	if !hasMore || last.ID == uuid.Nil {
		return
	}
	lastPublicID, err := publicID(publicid.KindAgentInput, last.ID)
	if err != nil {
		return nil, err
	}
	cursorValue := agentInputQueueCursor{
		DeliveryMode: string(last.DeliveryMode),
		InputRank:    last.InputRank,
		QueuedAt:     last.QueuedAt,
		ID:           lastPublicID,
	}
	if last.State == executionstore.AgentInputStateScheduled {
		cursorValue.ScheduledFor = last.ScheduledFor
	}
	token, err := encodeAgentInputQueueCursor(cursorValue)
	if err != nil {
		return nil, err
	}
	return &token, nil
}

type agentInputQueueCursor struct {
	DeliveryMode string     `json:"delivery_mode"`
	InputRank    int64      `json:"input_rank"`
	QueuedAt     time.Time  `json:"queued_at"`
	ScheduledFor *time.Time `json:"scheduled_for,omitempty"`
	ID           string     `json:"id"`
}

func encodeAgentInputQueueCursor(cursor agentInputQueueCursor) (string, error) {
	payload, err := json.Marshal(
		agentInputQueueCursor{
			DeliveryMode: cursor.DeliveryMode,
			InputRank:    cursor.InputRank,
			QueuedAt:     cursor.QueuedAt.UTC(),
			ScheduledFor: cursor.ScheduledFor,
			ID:           cursor.ID,
		},
	)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(payload), nil
}

func decodeAgentInputQueueCursor(raw string) (agentInputQueueCursor, error) {
	if len(raw) > maxCursorTokenLength {
		return agentInputQueueCursor{}, errInvalidCursor
	}
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return agentInputQueueCursor{}, errInvalidCursor
	}
	if len(payload) > maxCursorPayloadLength {
		return agentInputQueueCursor{}, errInvalidCursor
	}
	var cursor agentInputQueueCursor
	if err := json.Unmarshal(payload, &cursor); err != nil {
		return agentInputQueueCursor{}, errInvalidCursor
	}
	if cursor.DeliveryMode == "" {
		cursor.DeliveryMode = string(executionstore.DeliveryModeQueued)
	}
	if (cursor.DeliveryMode != string(executionstore.DeliveryModeSteering) &&
		cursor.DeliveryMode != string(executionstore.DeliveryModeQueued)) ||
		cursor.InputRank <= 0 || cursor.QueuedAt.IsZero() || cursor.ID == "" {
		return agentInputQueueCursor{}, errInvalidCursor
	}
	return cursor, nil
}

// positionCursor resumes a newest-first list keyed by a positive integer
// position, such as a profile generation. Scope ties it to one list.
type positionCursor struct {
	Before int64  `json:"before"`
	Scope  string `json:"scope"`
}

func encodePositionCursor(hasMore bool, before int64, scope string) (cursor *string, err error) {
	if !hasMore || before <= 1 {
		return
	}
	payload, err := json.Marshal(positionCursor{Before: before, Scope: scope})
	if err != nil {
		return nil, err
	}
	token := base64.RawURLEncoding.EncodeToString(payload)
	return &token, nil
}

// decodePositionCursor returns the exclusive upper bound a cursor encodes, or
// zero when no cursor was sent.
func decodePositionCursor(cursorParam *openapi.PageCursor, scope string) (int64, error) {
	if cursorParam == nil || *cursorParam == "" {
		return 0, nil
	}
	raw := *cursorParam
	if len(raw) > maxCursorTokenLength {
		return 0, errMalformedCursor
	}
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(payload) > maxCursorPayloadLength {
		return 0, errMalformedCursor
	}
	var cursor positionCursor
	if err := json.Unmarshal(payload, &cursor); err != nil || cursor.Before <= 1 || cursor.Before > math.MaxInt32 {
		return 0, errMalformedCursor
	}
	if cursor.Scope != scope {
		return 0, errors.New("cursor belongs to a different list; start again without a cursor")
	}
	return cursor.Before, nil
}
