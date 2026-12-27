package publicid

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRoundTripEveryKind(t *testing.T) {
	id := uuid.MustParse("019535d9-3df7-79fb-b466-fa907fa17f9e")
	seen := map[string]Kind{}
	for kind := range kindPrefixes {
		encoded, err := Encode(kind, id)
		require.NoError(t, err, "encode %s", kind)
		prefix, ok := Prefix(kind)
		require.True(t, ok, "missing prefix for kind %s", kind)
		prior, exists := seen[prefix]
		require.False(t, exists, "prefix %q used by both %s and %s", prefix, prior, kind)
		seen[prefix] = kind
		require.True(t, strings.HasPrefix(encoded, prefix+"_"), "encoded %s = %q, missing prefix %q", kind, encoded, prefix)
		require.Len(t, strings.TrimPrefix(encoded, prefix+"_"), 26, "encoded %s = %q, want 26-byte token", kind, encoded)
		got, err := Decode(kind, encoded)
		require.NoError(t, err, "decode %s", kind)
		require.Equal(t, id, got, "round trip %s", kind)
	}
}

func TestEncodingIsStableLowercaseNoPadding(t *testing.T) {
	id := uuid.MustParse("019535d9-3df7-79fb-b466-fa907fa17f9e")
	encoded, err := Encode(KindAgent, id)
	require.NoError(t, err)
	require.Equal(t, "agt_agktlwj56547xndg7kih7il7ty", encoded, "encoded")
}

func TestDecodeRejectsWrongPrefix(t *testing.T) {
	id := uuid.MustParse("019535d9-3df7-79fb-b466-fa907fa17f9e")
	encoded, err := Encode(KindAgent, id)
	require.NoError(t, err)
	_, err = Decode(KindProject, encoded)
	var wrong WrongPrefixError
	require.ErrorAs(t, err, &wrong, "decode wrong prefix error = %v", err)
	require.Equal(t, "proj", wrong.Want, "wrong prefix = %+v", wrong)
	require.Equal(t, "agt", wrong.Got, "wrong prefix = %+v", wrong)
}

func TestDecodeRejectsMalformed(t *testing.T) {
	for _, value := range []string{
		"", "agt", "agt_", "_abc", "agt_short", "agt_!!!!!!!!!!!!!!!!!!!!!!!!!!",
		"agt_AAAAAAAAAAAAAAAAAAAAAAAAAE",
		"agt_Aaaaaaaaaaaaaaaaaaaaaaaaae",
		"agt_aaaaaaaaaaaaaaaaaaaaaaaaaf",
		"agt_aaaaaaaaaaaaaaaaaaaaaaaaag",
		"agt_aaaaaaaaaaaaaaaaaaaaaaaaah",
		"agt_aaaaaaaaaaaaaaaaaaaaaaaaae ",
	} {
		t.Run(value, func(t *testing.T) {
			_, err := Decode(KindAgent, value)
			require.ErrorIs(t, err, ErrMalformed, "Decode(%q) error = %v, want malformed", value, err)
		})
	}
}

func TestNilUUIDRejected(t *testing.T) {
	_, err := Encode(KindAgent, uuid.Nil)
	require.ErrorIs(t, err, ErrNilUUID, "Encode nil error = %v", err)
	_, err = Decode(KindAgent, "agt_aaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.ErrorIs(t, err, ErrNilUUID, "Decode nil error = %v", err)
}
