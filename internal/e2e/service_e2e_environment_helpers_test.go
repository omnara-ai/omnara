//go:build integration && servicee2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/integrationredis"
	"github.com/omnara-ai/omnara/internal/testutil/testfs"
	"github.com/stretchr/testify/require"
)

type serviceE2EEnvironment struct {
	seed                  string
	root                  string
	repoRoot              string
	releaseLabel          string
	apiURL                string
	publicURL             string
	publicURLHost         string
	apiListenAddr         string
	apiMetricsURL         string
	apiMetricsListenAddr  string
	workerURL             string
	workerListenAddr      string
	maintenanceURL        string
	maintenanceListenAddr string
	containerAPIURL       string
	databaseURL           string
	redisURL              string
	secretEncryptionKey   string
	db                    *pgxpool.Pool
	// Providers to create besides the one in the project's config, keyed by
	// config name. An empty key uses a fake one.
	modelProviderAPIKeys map[string]string
}

func newServiceE2EEnvironment(t *testing.T, ctx context.Context, seed string) *serviceE2EEnvironment {
	return newServiceE2EEnvironmentWithOptions(t, ctx, seed, true, nil)
}

func newDaemonOnlyServiceE2EEnvironment(t *testing.T, ctx context.Context, seed string) *serviceE2EEnvironment {
	return newServiceE2EEnvironmentWithOptions(t, ctx, seed, false, nil)
}

var serviceE2ETemplate struct {
	once    sync.Once
	baseURL string
	name    string
	err     error
}

func newServiceE2EEnvironmentWithOptions(
	t *testing.T,
	ctx context.Context,
	seed string,
	requireDocker bool,
	db *pgxpool.Pool,
) *serviceE2EEnvironment {
	t.Helper()
	if requireDocker && runtime.GOOS == "windows" {
		t.Skip("Linux machine-daemon containers are outside the native Windows control-plane suite")
	}
	repoRoot, err := filepath.Abs("../..")
	require.NoError(t, err, "resolve repo root")
	uniqueSeed := fmt.Sprintf("%s-%d", seed, time.Now().UnixNano())
	tempBase := "/tmp"
	if runtime.GOOS == "windows" {
		tempBase = ""
	}
	//nolint:usetesting // t.TempDir cleanup fails on Docker's root-owned files.
	root, err := os.MkdirTemp(tempBase, "omnara-service-e2e-"+uniqueSeed+"-")
	require.NoError(t, err, "create service e2e root")
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	testfs.Prepare(t, root)
	if requireDocker {
		output, err := exec.CommandContext(ctx, "docker", "version").CombinedOutput()
		if err != nil {
			detail := strings.TrimSpace(string(output))
			if detail != "" {
				err = fmt.Errorf("%w: %s", err, detail)
			}
			if os.Getenv("OMNARA_REQUIRE_SERVICE_E2E") == "1" {
				t.Fatalf("docker is required for service E2E: %v", err)
			}
			t.Skipf("docker unavailable: %v", err)
		}
	}
	databaseURL := os.Getenv("OMNARA_TEST_DATABASE_URL")
	if databaseURL == "" {
		databaseURL = "postgres://omnara:omnara@127.0.0.1:55432/omnara?sslmode=disable"
	}
	redisURL := integrationredis.URL(t)
	integrationdb.AssertTestDatabaseURL(t, databaseURL)
	var databaseName string
	if db == nil {
		template := serviceE2ETemplateDatabase(t, repoRoot, databaseURL)
		databaseName = integrationdb.CreateDatabaseFromTemplate(t, ctx, databaseURL, template)
	} else {
		databaseName = db.Config().ConnConfig.Database
	}
	testDatabaseURL, err := databaseURLWithName(databaseURL, databaseName)
	require.NoError(t, err, "build service e2e database URL")
	if db == nil {
		db, err = storage.Open(ctx, testDatabaseURL)
		require.NoError(t, err, "open service e2e database")
		t.Cleanup(db.Close)
	}
	ports := freePorts(t, 3)
	apiPort := ports[0]
	apiMetricsPort := ports[1]
	maintenancePort := ports[2]
	containerPublicURL := "http://host.docker.internal:" + apiPort
	containerAPIURL := containerPublicURL + "/api/v1"
	env := &serviceE2EEnvironment{
		seed:                  uniqueSeed,
		root:                  root,
		repoRoot:              repoRoot,
		apiURL:                "http://127.0.0.1:" + apiPort,
		publicURL:             containerPublicURL,
		publicURLHost:         "host.docker.internal:" + apiPort,
		apiListenAddr:         "0.0.0.0:" + apiPort,
		apiMetricsURL:         "http://127.0.0.1:" + apiMetricsPort,
		apiMetricsListenAddr:  "0.0.0.0:" + apiMetricsPort,
		maintenanceURL:        "http://127.0.0.1:" + maintenancePort,
		maintenanceListenAddr: "0.0.0.0:" + maintenancePort,
		containerAPIURL:       containerAPIURL,
		databaseURL:           testDatabaseURL,
		redisURL:              redisURL,
		secretEncryptionKey:   "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		db:                    db,
	}
	return env
}

func dropServiceE2ERunDatabases() error {
	if serviceE2ETemplate.baseURL == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return integrationdb.DropRunDatabases(ctx, serviceE2ETemplate.baseURL)
}

func serviceE2ETemplateDatabase(t *testing.T, repoRoot, baseURL string) string {
	t.Helper()
	serviceE2ETemplate.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		serviceE2ETemplate.baseURL = baseURL
		name, err := integrationdb.CreateDatabase(ctx, baseURL)
		if err != nil {
			serviceE2ETemplate.err = fmt.Errorf("create template database: %w", err)
			return
		}
		serviceE2ETemplate.name = name
		templateURL, err := databaseURLWithName(baseURL, name)
		if err != nil {
			serviceE2ETemplate.err = err
			return
		}
		migratePath, err := buildServiceE2EBinary(ctx, repoRoot, "migrate", "./cmd/migrate", nil)
		if err != nil {
			serviceE2ETemplate.err = fmt.Errorf("build migrate: %w", err)
			return
		}
		cmd := exec.CommandContext(ctx, migratePath)
		cmd.Dir = repoRoot
		cmd.Env = serviceProcessEnv("OMNARA_DATABASE_URL="+templateURL,
			"OMNARA_MIGRATIONS_DIR="+filepath.Join(repoRoot, "migrations"))
		if output, err := cmd.CombinedOutput(); err != nil {
			serviceE2ETemplate.err = fmt.Errorf("run migrations: %w: %s", err, output)
		}
	})
	require.NoError(t, serviceE2ETemplate.err, "prepare service e2e template database")
	return serviceE2ETemplate.name
}

func TestDatabaseURLWithName(t *testing.T) {
	got, err := databaseURLWithName(
		"postgres://omnara:omnara@127.0.0.1:55432/omnara? db%6Eame=omnara&options=-c%20a%3Db+c&sslmode=disable", "clone")
	require.NoError(t, err, "rename database")
	require.Equal(t, "postgres://omnara:omnara@127.0.0.1:55432/clone?options=-c%20a%3Db+c&sslmode=disable", got,
		"renamed URL")
	_, err = databaseURLWithName("postgres://omnara:omnara@127.0.0.1:55432/omnara?application_name=x#&dbname=omnara",
		"clone")
	require.Error(t, err, "fragment dbname override")
}

func databaseURLWithName(databaseURL, name string) (string, error) {
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		return "", fmt.Errorf("parse database URL: %w", err)
	}
	parsed.Path = "/" + name
	var query []string
	for pair := range strings.SplitSeq(parsed.RawQuery, "&") {
		rawKey, _, _ := strings.Cut(pair, "=")
		if key, err := url.PathUnescape(strings.Trim(rawKey, " ")); err != nil || (key != "dbname" && key != "database") {
			query = append(query, pair)
		}
	}
	parsed.RawQuery = strings.Join(query, "&")
	namedURL := parsed.String()
	cfg, err := pgxpool.ParseConfig(namedURL)
	if err != nil {
		return "", fmt.Errorf("parse database URL: %w", err)
	}
	if cfg.ConnConfig.Database != name {
		return "", errors.New("database URL must not override the database name")
	}
	return namedURL, nil
}
