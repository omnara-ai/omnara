package modelcontext

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"

	"github.com/omnara-ai/omnara/internal/modelenvelope"
)

// AccountedValue goes on the wire unchanged. Its token cost replaces the
// serialized bytes, e.g. a deferred definition costs zero until it is loaded.
type AccountedValue struct {
	Value  any
	Tokens int
}

// MarshalJSONTo also keeps accounting metadata off the wire when the
// payload is encoded outside MarshalRequest.
func (v AccountedValue) MarshalJSONTo(enc *jsontext.Encoder) error {
	return jsonv2.MarshalEncode(enc, v.Value)
}

func (m RenderedMedia) InlineData(data string) AccountedValue {
	return AccountedValue{Value: data, Tokens: m.inputTokens()}
}

// ReplayOutput returns zero when replay must be estimated from its serialized bytes.
func ReplayOutput(usage modelenvelope.Usage) int {
	output := modelenvelope.NormalizeUsage(usage).OutputTokens
	if !output.Reported || output.Count <= 0 {
		return 0
	}
	return output.Count
}

// Record byte spans during encoding so the estimate includes exactly what the adapter sends.
func MarshalRequest(payload any) (json.RawMessage, int, error) {
	type span struct{ start, end int }
	var covered []span
	tokens := 0
	inside := false
	marshaler := jsonv2.MarshalToFunc(func(enc *jsontext.Encoder, item AccountedValue) error {
		// A cost for the whole value includes any nested accounted fields.
		if inside {
			return item.MarshalJSONTo(enc)
		}
		if item.Tokens < 0 || item.Tokens > math.MaxInt-tokens {
			return errors.New("rendered input token estimate overflows int")
		}
		// OutputOffset includes the delimiter written before the value.
		start := int(enc.OutputOffset())
		inside = true
		err := item.MarshalJSONTo(enc)
		inside = false
		if err != nil {
			return err
		}
		covered = append(covered, span{start, int(enc.OutputOffset())})
		tokens += item.Tokens
		return nil
	})
	body, err := jsonv2.Marshal(payload, json.DefaultOptionsV1(), jsonv2.WithMarshalers(marshaler))
	if err != nil {
		return nil, 0, err
	}
	var text serializedText
	offset := 0
	for _, s := range covered {
		if s.start < offset || s.end > len(body) {
			return nil, 0, errors.New("overlapping request input spans")
		}
		text.add(body[offset:s.start])
		offset = s.end
	}
	text.add(body[offset:])
	if text.tokens() > math.MaxInt-tokens {
		return nil, 0, errors.New("rendered input token estimate overflows int")
	}
	return body, tokens + text.tokens(), nil
}

func (m RenderedMedia) inputTokens() int {
	if m.TokenEstimate > 0 {
		return m.TokenEstimate
	}
	if m.Media.Kind == AttachmentKindImage {
		return DefaultImageTokenEstimate
	}
	return DefaultBinaryDocumentTokenEstimate
}
