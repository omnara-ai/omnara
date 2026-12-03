package discord

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/stretchr/testify/require"
)

func callbackID(t *testing.T) string {
	t.Helper()
	id, err := publicid.Encode(publicid.KindAgentInteraction, uuid.MustParse("11111111-2222-4333-8444-555555555555"))
	require.NoError(t, err)
	custom, err := EncodeCustomID(CustomID{InteractionID: id, Action: "approve"})
	require.NoError(t, err)
	return custom
}

func signedRequest(private ed25519.PrivateKey, body string, timestamp time.Time) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/discord/interactions", nil)
	ts := strconv.FormatInt(timestamp.Unix(), 10)
	sig := ed25519.Sign(private, []byte(ts+body))
	r.Header.Set("X-Signature-Timestamp", ts)
	r.Header.Set("X-Signature-Ed25519", hex.EncodeToString(sig))
	return r
}

func interactionFixture(t *testing.T, intake InteractionIntake) (*InteractionHandler, ed25519.PrivateKey) {
	t.Helper()
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	handler, err := NewInteractionHandler("111", hex.EncodeToString(pub), intake)
	require.NoError(t, err)
	return handler, private
}

func TestInteractionSignaturePingAndActor(t *testing.T) {
	var receipts []Interaction
	handler, private := interactionFixture(t, func(ctx context.Context, i Interaction) (InteractionResponse, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > InteractionTimeout {
			t.Error("intake misses ack budget")
		}
		receipts = append(receipts, i)
		return Acknowledge(i), nil
	})
	for _, test := range []struct {
		body         string
		responseType int
		actor        string
	}{
		{`{"id":"999","application_id":"111","type":1}`, 1, ""},
		{
			`{"id":"999","application_id":"111","type":2,"guild_id":"333","channel_id":"444","member":{"user":{"id":"888"}},"data":{"name":"ask","options":[{"name":"text","type":3,"value":"help"}]}}`, 4, "888",
		},
		{fmt.Sprintf(
			`{"id":"999","application_id":"111","type":3,"channel_id":"555","user":{"id":"777"},"data":{"custom_id":%q}}`, callbackID(t)), 6, "777"},
	} {
		w := httptest.NewRecorder()
		handler.Serve(w, signedRequest(private, test.body, time.Now()), []byte(test.body))
		var response InteractionResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Type != test.responseType {
			t.Fatalf("status=%d, response=%s", w.Code, w.Body.String())
		}
		if test.actor != "" && receipts[len(receipts)-1].Actor().ID != test.actor {
			t.Error("wrong actor")
		}
	}
	require.Equal(t, 2, len(receipts), "ping required durable application intake")
}

func TestInteractionsRejectUnverifiedOrWrongIdentity(t *testing.T) {
	var calls int
	handler, private := interactionFixture(t, func(ctx context.Context, i Interaction) (InteractionResponse, error) {
		calls++
		return Acknowledge(i), nil
	})
	body := `{"id":"999","application_id":"111","type":1}`
	for _, mode := range []string{"missing signature", "tampered", "stale", "future",
		"wrong app", "oversized", "bad custom ID", "missing actor"} {
		t.Run(mode, func(t *testing.T) {
			payload, timestamp := body, time.Now()
			want := http.StatusUnauthorized
			switch mode {
			case "stale":
				timestamp = timestamp.Add(-6 * time.Minute)
			case "future":
				timestamp = timestamp.Add(6 * time.Minute)
			case "wrong app":
				payload = `{"id":"999","application_id":"333","type":1}`
				want = http.StatusBadRequest
			case "oversized":
				payload = strings.Repeat("x", InteractionMaxBytes+1)
			case "bad custom ID":
				payload = `{"id":"999","application_id":"111","type":3,"channel_id":"555",` +
					`"user":{"id":"777"},"data":{"custom_id":"scope:other"}}`
				want = http.StatusBadRequest
			case "missing actor":
				payload = `{"id":"999","application_id":"111","type":2,"channel_id":"555"}`
				want = http.StatusBadRequest
			}
			r := signedRequest(private, payload, timestamp)
			if mode == "missing signature" {
				r.Header.Del("X-Signature-Ed25519")
			}
			if mode == "tampered" {
				r.Header.Set("X-Signature-Timestamp", strconv.FormatInt(time.Now().Unix()+1, 10))
			}
			w := httptest.NewRecorder()
			handler.Serve(w, r, []byte(payload))
			require.Equal(t, want, w.Code, "status")
			require.Equal(t, 0, calls, "status")
		})
	}
}

type ackRecorder struct {
	*httptest.ResponseRecorder
	written atomic.Bool
}

func (w *ackRecorder) WriteHeader(code int) {
	w.written.Store(true)
	w.ResponseRecorder.WriteHeader(code)
}
func (w *ackRecorder) Write(body []byte) (int, error) {
	w.written.Store(true)
	return w.ResponseRecorder.Write(body)
}

func TestInteractionAckWaitsForDurableIntake(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			handler, private := interactionFixture(t, func(ctx context.Context, i Interaction) (InteractionResponse, error) {
				close(entered)
				<-release
				if fail {
					return InteractionResponse{}, errors.New("private database error")
				}
				return Acknowledge(i), nil
			})
			body := `{"id":"999","application_id":"111","type":2,"channel_id":"555","user":{"id":"777"}}`
			r := signedRequest(private, body, time.Now())
			w := &ackRecorder{ResponseRecorder: httptest.NewRecorder()}
			go func() { handler.Serve(w, r, []byte(body)); close(done) }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("intake not called")
			}
			require.False(t, w.written.Load(), "acknowledged before durable commit")
			close(release)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("ack did not finish")
			}
			want := http.StatusOK
			if fail {
				want = http.StatusServiceUnavailable
			}
			require.Equal(t, want, w.Code, "response")
			require.NotContains(t, w.Body.String(), "private", "response")
		})
	}
}

func TestExpiredIntakeDoesNotAckSuccess(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	handler, private := interactionFixture(t, func(ctx context.Context, i Interaction) (InteractionResponse, error) {
		cancel()
		return Acknowledge(i), nil
	})
	body := `{"id":"999","application_id":"111","type":2,"channel_id":"555","user":{"id":"777"}}`
	r := signedRequest(private, body, time.Now())
	w := httptest.NewRecorder()
	handler.Serve(w, r.WithContext(ctx), []byte(body))
	require.Equal(t, http.StatusServiceUnavailable, w.Code, "acknowledged after deadline/cancellation")
}

func TestCustomIDsButtonsAndModalResponses(t *testing.T) {
	raw := callbackID(t)
	require.LessOrEqual(t, len(raw), 100, "custom ID exceeds Discord limit")
	id, err := DecodeCustomID(raw)
	require.NoError(t, err, "custom ID did not round trip")
	require.Equal(t, "approve", id.Action, "custom ID did not round trip")
	for _, raw := range []string{"om1:agent_id:approve", raw + ":scope",
		"om1:" + id.InteractionID + ":" + strings.Repeat("x", 33)} {
		_, err := DecodeCustomID(raw)
		require.Error(t, err, "accepted malformed custom ID")
	}
	button := Component{Type: 2, Style: 3, Label: "Approve", CustomID: raw}
	require.NoError(t, validateRows([]ActionRow{{Type: 1, Components: []Component{button}}}, false))
	require.Error(t, validateRows([]ActionRow{{Type: 1, Components: []Component{button, button}}}, false),
		"accepted duplicate component identities")
	input := Component{Type: 4, Style: 2, Label: "Your answer", CustomID: "answer", MaxLength: 4000}
	modal := InteractionResponse{Type: 9, Data: &InteractionResponseData{Title: "Answer", CustomID: raw,
		Components: []ActionRow{{Type: 1, Components: []Component{input}}}}}
	require.True(t, validResponse(3, modal), "invalid modal response eligibility")
	require.False(t, validResponse(5, modal), "invalid modal response eligibility")
	require.False(t, validResponse(2, InteractionResponse{Type: 6}), "slash command allowed component-only ack")
}
