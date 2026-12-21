package oteltrace

import (
	"encoding/hex"
	"strings"

	"go.opentelemetry.io/collector/pdata/pcommon"
)

// RemoteParent is the W3C traceparent a caller sent with the request that
// opened a turn. A turn that has one joins the caller's trace instead of
// starting its own. The caller's tracestate is not kept: the context is never
// propagated onward, and exported spans are sampled by the exporter rather
// than as the tracestate may claim.
type RemoteParent struct {
	TraceID pcommon.TraceID
	SpanID  pcommon.SpanID
	Flags   byte
}

// IsZero reports whether the turn has no remote parent.
func (parent RemoteParent) IsZero() bool {
	return parent.TraceID.IsEmpty()
}

// NormalizeTraceParent returns the traceparent header value in the form it is
// stored in. As the specification requires, a malformed traceparent is
// ignored rather than rejected.
func NormalizeTraceParent(traceparent string) string {
	parsed, ok := ParseRemoteParent(traceparent)
	if !ok {
		return ""
	}
	return "00-" + parsed.TraceID.String() + "-" + parsed.SpanID.String() + "-" + hex.EncodeToString([]byte{parsed.Flags})
}

// ParseRemoteParent reads a W3C traceparent header value.
func ParseRemoteParent(traceparent string) (RemoteParent, bool) {
	traceparent = strings.TrimSpace(traceparent)
	// version "-" trace-id "-" parent-id "-" trace-flags
	const length = 2 + 1 + 32 + 1 + 16 + 1 + 2
	if len(traceparent) < length || traceparent[2] != '-' || traceparent[35] != '-' || traceparent[52] != '-' {
		return RemoteParent{}, false
	}
	var version, flags [1]byte
	var parent RemoteParent
	if !decodeLowerHex(version[:], traceparent[:2]) ||
		!decodeLowerHex(parent.TraceID[:], traceparent[3:35]) ||
		!decodeLowerHex(parent.SpanID[:], traceparent[36:52]) ||
		!decodeLowerHex(flags[:], traceparent[53:55]) {
		return RemoteParent{}, false
	}
	switch {
	case version[0] == 0xff:
		return RemoteParent{}, false
	case version[0] == 0 && len(traceparent) != length:
		return RemoteParent{}, false
	// A later version may append fields after the ones this version defines.
	case len(traceparent) > length && traceparent[length] != '-':
		return RemoteParent{}, false
	}
	if parent.TraceID.IsEmpty() || parent.SpanID.IsEmpty() {
		return RemoteParent{}, false
	}
	parent.Flags = flags[0]
	return parent, true
}

func decodeLowerHex(target []byte, text string) bool {
	// The specification allows lowercase hex digits only.
	if strings.ToLower(text) != text {
		return false
	}
	_, err := hex.Decode(target, []byte(text))
	return err == nil
}
