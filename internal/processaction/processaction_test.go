package processaction

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDecodeWritePayload(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		raw  json.RawMessage
		ok   bool
	}{
		{name: "data", raw: json.RawMessage(`{"data":"hello"}`), ok: true},
		{name: "empty data", raw: json.RawMessage(`{"data":""}`)},
		{name: "removed close_stdin", raw: json.RawMessage(`{"data":"hello","close_stdin":true}`)},
		{name: "empty", raw: json.RawMessage(`{}`)},
		{name: "null", raw: json.RawMessage(`{"data":null}`)},
		{name: "unknown", raw: json.RawMessage(`{"data":"hello","extra":true}`)},
		{name: "too large", raw: json.RawMessage(`{"data":"` + strings.Repeat("x", MaxWriteBytes+1) + `"}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := DecodeWritePayload(test.raw)
			require.Equal(t, test.ok, err == nil, "DecodeWritePayload() error = %v", err)
		})
	}
}

func TestDecodeReadPayload(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		raw  json.RawMessage
		ok   bool
	}{
		{name: "defaults", raw: json.RawMessage(`{}`), ok: true},
		{name: "explicit", raw: json.RawMessage(`{"cursor":4,"max_bytes":128,"wait_ms":20}`), ok: true},
		{name: "negative cursor", raw: json.RawMessage(`{"cursor":-1}`)},
		{name: "negative bytes", raw: json.RawMessage(`{"max_bytes":-1}`)},
		{name: "excess wait", raw: json.RawMessage(`{"wait_ms":86400001}`)},
		{name: "null", raw: json.RawMessage(`{"cursor":null}`)},
		{name: "unknown", raw: json.RawMessage(`{"extra":true}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := DecodeReadPayload(test.raw)
			require.Equal(t, test.ok, err == nil, "DecodeReadPayload() error = %v", err)
		})
	}
}

func TestKindClassification(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		kind     Kind
		valid    bool
		mutating bool
	}{
		{kind: KindWrite, valid: true, mutating: true},
		{kind: KindRead, valid: true},
		{kind: KindInterrupt, valid: true, mutating: true},
		{kind: KindTerminate, valid: true, mutating: true},
		{kind: Kind("invalid")},
	} {
		require.Equal(t, test.valid, test.kind.Valid(), "kind %q", test.kind)
		require.Equal(t, test.mutating, test.kind.Mutating(), "kind %q", test.kind)
	}
}

func TestDecodeEmptyPayload(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		raw  json.RawMessage
		ok   bool
	}{
		{name: "object", raw: json.RawMessage(`{}`), ok: true},
		{name: "unknown", raw: json.RawMessage(`{"extra":true}`)},
		{name: "null", raw: json.RawMessage(`null`)},
		{name: "missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := DecodeEmptyPayload(test.raw)
			require.Equal(t, test.ok, err == nil, "DecodeEmptyPayload() error = %v", err)
		})
	}
}

func TestMinOutputRawBytesCountsReplacementSymbolsAsOneByte(t *testing.T) {
	t.Parallel()
	for output, want := range map[string]int{
		"":                          0,
		"plain":                     5,
		NULSymbol + "a" + NULSymbol: 3,
		InvalidUTF8Symbol + "é":     3,
	} {
		require.Equal(t, want, MinOutputRawBytes(output), "MinOutputRawBytes(%q)", output)
	}
}
