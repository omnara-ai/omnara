package integrationlock

import (
	"os"
	"path/filepath"
)

func Acquire() (func(), error) {
	file, err := os.OpenFile(filepath.Join(os.TempDir(), "omnara-integration-db.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(file); err != nil {
		_ = file.Close()
		return nil, err
	}
	return func() { _ = file.Close() }, nil
}
