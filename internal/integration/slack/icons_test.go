package slack

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDefaultAppIconValid(t *testing.T) {
	icon := DefaultAppIcon()
	if icon.Filename != "default-app-icon.png" || icon.ContentType != "image/png" || len(icon.Content) == 0 {
		t.Fatalf("default icon = %+v bytes=%d", icon, len(icon.Content))
	}
	validated, err := NewAppIcon(icon.Filename, icon.Content)
	require.NoError(t, err, "validate default icon")
	require.Equal(t, icon.Filename, validated.Filename, "validated default icon = %+v", validated)
	require.Equal(t, icon.ContentType, validated.ContentType, "validated default icon = %+v", validated)
}

func TestNewAppIconRejectsSmallImage(t *testing.T) {
	content, err := base64.StdEncoding.DecodeString(
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGNgYGBgAAAABQABh6FO1AAAAABJRU5ErkJggg==",
	)
	require.NoError(t, err, "decode test icon")
	_, err = NewAppIcon("small.png", content)
	require.Error(t, err, "NewAppIcon error")
	require.Contains(t, err.Error(), "between 512x512 and 2000x2000", "NewAppIcon error")
}
