package listing

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

const testCursorPublicID = "agt_aaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestKeysetCursorRoundTrip(t *testing.T) {
	createdAt := time.Date(2026, 6, 22, 8, 30, 15, 123456789, time.UTC)

	token, err := EncodeKeysetToken(createdAt, testCursorPublicID, "")
	if err != nil {
		t.Fatalf("encode cursor: %v", err)
	}
	if token == "" {
		t.Fatal("expected non-empty cursor token")
	}

	got, err := DecodeKeysetToken(token, "")
	if err != nil {
		t.Fatalf("decode round-trip cursor: %v", err)
	}
	if !got.CreatedAt.Equal(createdAt) {
		t.Fatalf("created_at round-trip = %s, want %s", got.CreatedAt, createdAt)
	}
	if got.ID != testCursorPublicID {
		t.Fatalf("id round-trip = %q, want %q", got.ID, testCursorPublicID)
	}
}

func TestKeysetCursorCarriesPublicIDNotRawUUID(t *testing.T) {
	createdAt := time.Date(2026, 6, 22, 8, 30, 15, 0, time.UTC)
	token, err := EncodeKeysetToken(createdAt, testCursorPublicID, "")
	if err != nil {
		t.Fatalf("encode cursor: %v", err)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatalf("base64 decode token: %v", err)
	}
	if got := string(decoded); !strings.Contains(got, testCursorPublicID) {
		t.Fatalf("cursor payload %q does not carry the public id %q", got, testCursorPublicID)
	}
}

func TestKeysetCursorNormalizesToUTC(t *testing.T) {
	loc := time.FixedZone("UTC+5", 5*60*60)
	createdAt := time.Date(2026, 6, 22, 13, 30, 15, 0, loc)

	token, err := EncodeKeysetToken(createdAt, testCursorPublicID, "")
	if err != nil {
		t.Fatalf("encode cursor: %v", err)
	}
	got, err := DecodeKeysetToken(token, "")
	if err != nil {
		t.Fatalf("decode cursor: %v", err)
	}
	if !got.CreatedAt.Equal(createdAt) {
		t.Fatalf("created_at instant changed across encode: %s vs %s", got.CreatedAt, createdAt)
	}
	if got.CreatedAt.Location() != time.UTC {
		t.Fatalf("decoded cursor location = %s, want UTC", got.CreatedAt.Location())
	}
}

func TestKeysetCursorToleratesUnknownFields(t *testing.T) {
	payload := `{"created_at":"2026-06-22T08:30:15Z","id":"agt_aaaaaaaaaaaaaaaaaaaaaaaaaa","future":"value"}`
	token := base64.RawURLEncoding.EncodeToString([]byte(payload))
	if _, err := DecodeKeysetToken(token, ""); err != nil {
		t.Fatalf("expected forward-compatible decode, got %v", err)
	}
}

func TestDecodeKeysetCursorRejectsMalformed(t *testing.T) {
	zeroTimePayload := base64.RawURLEncoding.EncodeToString([]byte(`{"id":"agt_aaaaaaaaaaaaaaaaaaaaaaaaaa"}`))
	emptyIDPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"created_at":"2026-06-22T08:30:15Z","id":""}`))
	garbageJSONPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"created_at":"2026-06-22T08:30:15Z"`))
	notJSONPayload := base64.RawURLEncoding.EncodeToString([]byte("not json"))
	oversizedPayload := base64.RawURLEncoding.EncodeToString(
		[]byte(
			`{"created_at":"2026-06-22T08:30:15Z","id":"agt_aaaaaaaaaaaaaaaaaaaaaaaaaa","padding":"` + strings.Repeat(
				"x",
				MaxCursorPayloadLength,
			) + `"}`,
		),
	)

	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "oversized token", token: strings.Repeat("a", MaxCursorTokenLength+1)},
		{name: "oversized payload", token: oversizedPayload},
		{name: "not base64", token: "!!!not-base64!!!"},
		{name: "base64 of non-json", token: notJSONPayload},
		{name: "truncated json", token: garbageJSONPayload},
		{name: "missing created_at", token: zeroTimePayload},
		{name: "empty id", token: emptyIDPayload},
		{name: "empty", token: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeKeysetToken(tc.token, ""); err == nil {
				t.Fatalf("expected malformed cursor %q to be rejected", tc.token)
			}
		})
	}
}
