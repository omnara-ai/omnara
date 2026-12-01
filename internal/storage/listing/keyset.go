package listing

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"
)

const MaxCursorTokenLength = 1024
const MaxCursorPayloadLength = 768

var errInvalidCursor = errors.New("invalid cursor")

type KeysetToken struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

func EncodeKeysetToken(createdAt time.Time, publicID string) (string, error) {
	payload, err := json.Marshal(KeysetToken{CreatedAt: createdAt.UTC(), ID: publicID})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(payload), nil
}

func DecodeKeysetToken(raw string) (KeysetToken, error) {
	if len(raw) > MaxCursorTokenLength {
		return KeysetToken{}, errInvalidCursor
	}
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return KeysetToken{}, errInvalidCursor
	}
	if len(payload) > MaxCursorPayloadLength {
		return KeysetToken{}, errInvalidCursor
	}
	var cursor KeysetToken
	if err := json.Unmarshal(payload, &cursor); err != nil {
		return KeysetToken{}, errInvalidCursor
	}
	if cursor.CreatedAt.IsZero() || cursor.ID == "" {
		return KeysetToken{}, errInvalidCursor
	}
	return cursor, nil
}
