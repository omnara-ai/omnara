package skills

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDownloadTokenIsBoundToMachineSkillAndRevision(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	token, expiresAt, err := MintDownloadToken(key, "skl_one", "skr_one", "mch_one", now)
	require.NoError(t, err, "mint token")
	require.NoError(t, VerifyDownloadToken(key, token, "skl_one", "skr_one", "mch_one", expiresAt, now), "verify token")
	for name, values := range map[string][3]string{
		"skill":    {"skl_two", "skr_one", "mch_one"},
		"revision": {"skl_one", "skr_two", "mch_one"},
		"machine":  {"skl_one", "skr_one", "mch_two"},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, VerifyDownloadToken(key, token, values[0], values[1], values[2], expiresAt,
				now), ErrInvalidDownloadToken, "verify changed binding error")
		})
	}
	require.ErrorIs(t, VerifyDownloadToken(key, token, "skl_one", "skr_one", "mch_one", expiresAt,
		now.Add(DownloadTokenTTL+time.Second)), ErrDownloadTokenExpired, "verify expired token error")
}
