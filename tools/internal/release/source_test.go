package release

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateCommit(t *testing.T) {
	t.Parallel()

	require.NoError(t, ValidateCommit(strings.Repeat("a", 40)), "validate commit")
	for _, commit := range []string{"", strings.Repeat("a", 39), strings.Repeat("A", 40), strings.Repeat("g", 40)} {
		require.Error(t, ValidateCommit(commit), "ValidateCommit(%q) succeeded", commit)
	}
}

func TestAppendGitHubOutputs(t *testing.T) {
	t.Parallel()

	output := filepath.Join(t.TempDir(), "github-output")
	require.NoError(t, os.WriteFile(output, []byte("existing=value\n"), 0o600), "write output")
	require.NoError(t, AppendGitHubOutputs(output, Output{Name: "version", Value: "v1.2.3"},
		Output{Name: "source_commit", Value: strings.Repeat("a", 40)}), "append outputs")
	data, err := os.ReadFile(output)
	require.NoError(t, err, "read output")
	want := "existing=value\nversion=v1.2.3\nsource_commit=" + strings.Repeat("a", 40) + "\n"
	require.Equal(t, want, string(data), "outputs = %q", data)
}

func TestAppendGitHubOutputsRejectsUnsafeValues(t *testing.T) {
	t.Parallel()

	output := filepath.Join(t.TempDir(), "github-output")
	require.NoError(t, os.WriteFile(output, nil, 0o600), "write output")
	for _, outputs := range [][]Output{
		{{Name: "bad-name", Value: "value"}},
		{{Name: "version", Value: "v1.2.3"}, {Name: "source_commit", Value: "abc\nother=value"}},
	} {
		require.Error(t, AppendGitHubOutputs(output, outputs...), "AppendGitHubOutputs(%+v) succeeded", outputs)
		data, err := os.ReadFile(output)
		require.NoError(t, err, "read output")
		require.Len(t, data, 0, "output changed to")
	}
}

func TestResolveSourceCommit(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	runGitTest(t, directory, "init", "--initial-branch=main")
	runGitTest(t, directory, "config", "user.email", "release@example.com")
	runGitTest(t, directory, "config", "user.name", "Release Test")
	require.NoError(t, os.WriteFile(filepath.Join(directory, "file"), []byte("main"), 0o600), "write file")
	runGitTest(t, directory, "add", "file")
	runGitTest(t, directory, "commit", "-m", "main")

	mainCommit := gitOutputTest(t, directory, "rev-parse", "HEAD")
	got, err := ResolveSourceCommit(context.Background(), directory, "refs/heads/main")
	require.NoError(t, err, "resolve main source")
	require.Equal(t, mainCommit, got, "source commit")

	runGitTest(t, directory, "checkout", "-b", "feature")
	require.NoError(t, os.WriteFile(filepath.Join(directory, "file"), []byte("feature"), 0o600), "write feature file")
	runGitTest(t, directory, "add", "file")
	runGitTest(t, directory, "commit", "-m", "feature")
	_, err = ResolveSourceCommit(context.Background(), directory, "refs/heads/main")
	require.Error(t, err, "resolve feature source error")
	require.Contains(t, err.Error(), "must belong to main", "resolve feature source error")

	missingRef := "refs/heads/missing"
	_, err = ResolveSourceCommit(context.Background(), directory, missingRef)
	require.Error(t, err, "resolve missing main ref error")
	require.Contains(t, err.Error(), missingRef, "resolve missing main ref error")
}

func runGitTest(t *testing.T, directory string, args ...string) {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = directory
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
}

func gitOutputTest(t *testing.T, directory string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = directory
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(output))
}
