package integrationdb

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func MigrationFiles(t testing.TB, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == "go_migrations.go" || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if ext := filepath.Ext(name); ext != ".go" && ext != ".sql" {
			continue
		}
		if !strings.HasPrefix(name, fmt.Sprintf("%06d_", len(files)+1)) {
			t.Fatalf("expected migration %06d, found %s in %s", len(files)+1, name, dir)
		}
		files = append(files, filepath.Join(dir, name))
	}
	if len(files) == 0 {
		t.Fatalf("no migrations in %s", dir)
	}
	return files
}
