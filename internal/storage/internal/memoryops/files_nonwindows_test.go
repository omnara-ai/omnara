//go:build !windows

package memoryops

import (
	"io/fs"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func blockStoreRemoval(t *testing.T, files *Filesystem, ref StoreRef) (func(), error) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("requires filesystem permission enforcement")
	}
	require.NoError(t, files.root.Chmod(ref.path, 0500))
	return sync.OnceFunc(func() {
		assert.NoError(t, files.root.Chmod(ref.path, 0700))
	}), fs.ErrPermission
}
