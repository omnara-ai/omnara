package testutil

import (
	"archive/zip"
	"bytes"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func MustZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f, err := w.Create(name)
		require.NoError(t, err, "zip create %q", name)
		_, err = f.Write([]byte(files[name]))
		require.NoError(t, err, "zip write %q", name)
	}
	require.NoError(t, w.Close(), "zip close")
	return buf.Bytes()
}
