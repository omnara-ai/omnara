package config

import (
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	registryPath, err := filepath.Abs("mcp-registry.json")
	if err == nil {
		err = os.Setenv("OMNARA_MCP_REGISTRY_SNAPSHOT_PATH", registryPath)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "set registry path fixture:", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestLoadUsesDefaults(t *testing.T) {
	t.Setenv("OMNARA_DEFER_MCP_SESSIONS", "")
	t.Setenv("OMNARA_WORKER_CLAIM_CONCURRENCY", "")
	t.Setenv("OMNARA_WORKER_DRAIN_TIMEOUT", "")
	t.Setenv("OMNARA_EVENT_WEBHOOK_PER_ORG_CONCURRENCY", "")
	t.Setenv("OMNARA_API_ADDR", "")
	t.Setenv("OMNARA_LOG_LEVEL", "")
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_MCP_REGISTRY_SNAPSHOT_PATH", "")

	cfg, err := Load()
	require.NoError(t, err, "load config")

	require.Equal(t, ":8080", cfg.APIAddr, "expected default addr")
	require.Equal(t, "/app/mcp-registry/mcp-registry.json", cfg.MCPRegistrySnapshotPath,
		"expected container registry path default")
	require.Equal(t, ":8081", cfg.APIMetricsAddr, "expected default api metrics addr")
	require.Equal(t, ":8082", cfg.WorkerMetricsAddr, "expected default worker health and metrics addr")
	require.Equal(t, ":8083", cfg.MaintenanceMetricsAddr, "expected default maintenance health and metrics addr")
	require.Equal(t, "info", cfg.LogLevel, "expected default log level")
	require.NotEmpty(t, cfg.DatabaseURL, "expected insecure dev default database url")
	require.Equal(t, "redis://127.0.0.1:6379/0", cfg.RedisURL, "expected insecure dev default redis url")
	require.Equal(t, 128, cfg.WorkerEventWebhookConcurrency, "expected default event webhook concurrency 128")
	require.Equal(t, 128, cfg.EventWebhookPerOrgConcurrency, "expected default per-org event webhook concurrency 128")
	require.Equal(t, 1024, cfg.WorkerDiscordCapacity, "expected default Discord capacity 1024")
	require.Equal(t, 4, cfg.WorkerInboxCapacity, "expected default worker inbox capacity 4")
	require.False(t, cfg.DeferMCPSessions)
	require.Equal(t, 4, cfg.WorkerCapacity, "expected default worker capacity 4")
	require.Equal(t, 16, cfg.WorkerClaimConcurrency, "expected default claim concurrency 16")
	require.Equal(t, 32, cfg.WorkerAsyncToolCapacity, "expected default worker async tool capacity 32")
	require.Equal(t, 8, cfg.WorkerBackgroundToolCapacity, "expected default worker background tool capacity 8")
	if cfg.WorkerDrainTimeout != 20*time.Second {
		t.Fatalf("expected default worker drain timeout 20s, got %s", cfg.WorkerDrainTimeout)
	}
	require.Equal(t, defaultDaemonSocketFallbackDrainInterval, cfg.DaemonSocketFallbackDrainInterval,
		"expected default daemon socket fallback drain interval")
	require.Equal(t, defaultDaemonSocketFallbackDrainJitter, cfg.DaemonSocketFallbackDrainJitter,
		"expected default daemon socket fallback drain jitter")
	require.Equal(t, DefaultDaemonReleaseURL, cfg.DaemonReleaseURL, "expected default daemon release url")
	require.Equal(t, WebServingDisabled, cfg.WebServing, "expected disabled web serving by default")
	require.Equal(t, "https://omnara.com", cfg.OpenRouterSiteURL, "unexpected OpenRouter attribution defaults: %+v", cfg)
	require.Equal(t, "Omnara", cfg.OpenRouterAppTitle, "unexpected OpenRouter attribution defaults: %+v", cfg)
	require.Len(t, cfg.OpenRouterAppCategories, 1, "unexpected OpenRouter attribution defaults: %+v", cfg)
	require.Equal(t, "cloud-agent", cfg.OpenRouterAppCategories[0], "unexpected OpenRouter attribution defaults: %+v", cfg)
}

func TestLoadPublicURL(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_PUBLIC_URL", " http://localhost:5173/ ")

	cfg, err := Load()
	require.NoError(t, err, "load config")
	require.Equal(t, "http://localhost:5173", cfg.PublicURL, "expected public URL")
	require.Equal(t, "http://localhost:5173/api/v1", cfg.PublicAPIURL, "expected derived public API URL")
}

func TestLoadPrivateNetworkAllowlists(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_PRIVATE_ENDPOINT_CIDRS", "10.0.0.0/8, 127.0.0.1:8080")
	t.Setenv("OMNARA_WEB_FETCH_PRIVATE_CIDRS", "10.0.3.0/24")

	cfg, err := Load()
	require.NoError(t, err, "load config")
	if !cfg.EndpointAllowlist.Contains(net.ParseIP("10.1.2.3"), 443) ||
		!cfg.EndpointAllowlist.PermitsLocalhost(8080) || cfg.WebFetchAllowlist.Contains(net.ParseIP("10.1.2.3"), 443) ||
		!cfg.WebFetchAllowlist.Contains(net.ParseIP("10.0.3.5"), 80) {
		t.Fatalf("allowlists not loaded as configured: %+v %+v", cfg.EndpointAllowlist, cfg.WebFetchAllowlist)
	}

	for _, key := range []string{"OMNARA_PRIVATE_ENDPOINT_CIDRS", "OMNARA_WEB_FETCH_PRIVATE_CIDRS"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "10.0.0.0/8,169.254.169.254")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("load with an always-blocked entry error = %v, want a %s error", err, key)
			}
		})
	}
}

func TestLoadPublicAPIURL(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_PUBLIC_URL", "https://app.example.com")
	t.Setenv("OMNARA_PUBLIC_API_URL", " https://api.example.com/v1/ ")

	cfg, err := Load()
	require.NoError(t, err, "load config")
	require.Equal(t, "https://api.example.com/v1", cfg.PublicAPIURL, "expected configured public API URL")
}

func TestValidateAPIRejectsInvalidPublicAPIURL(t *testing.T) {
	for _, value := range []string{
		"api.example.com/v1",
		"https://user@api.example.com/v1",
		"https://api.example.com/v1?region=us",
		"https://api.example.com/v1#fragment",
	} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
			t.Setenv("OMNARA_PUBLIC_URL", "https://app.example.com")
			t.Setenv("OMNARA_PUBLIC_API_URL", value)

			cfg, err := Load()
			require.NoError(t, err, "load config")
			if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "OMNARA_PUBLIC_API_URL") {
				t.Fatalf("expected OMNARA_PUBLIC_API_URL validation error, got %v", err)
			}
		})
	}
}

func TestValidateAPIRejectsPublicAPIURLWithoutPublicURL(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_PUBLIC_URL", "")
	t.Setenv("OMNARA_PUBLIC_API_URL", "https://api.example.com/v1")

	cfg, err := Load()
	require.NoError(t, err, "load config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "OMNARA_PUBLIC_URL") {
		t.Fatalf("expected OMNARA_PUBLIC_URL dependency error, got %v", err)
	}
}

func TestLoadOpenRouterAttributionEnv(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_OPENROUTER_SITE_URL", " https://self-host.example/ ")
	t.Setenv("OMNARA_OPENROUTER_APP_TITLE", " Self Host ")
	t.Setenv("OMNARA_OPENROUTER_APP_CATEGORIES", "cloud-agent,programming-app")

	cfg, err := Load()
	require.NoError(t, err, "load config")
	if cfg.OpenRouterSiteURL != "https://self-host.example" ||
		cfg.OpenRouterAppTitle != "Self Host" ||
		len(cfg.OpenRouterAppCategories) != 2 ||
		cfg.OpenRouterAppCategories[0] != "cloud-agent" ||
		cfg.OpenRouterAppCategories[1] != "programming-app" {
		t.Fatalf("unexpected OpenRouter attribution config: %+v", cfg)
	}
}

func TestLoadOpenRouterAttributionAcceptsFutureCategories(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_OPENROUTER_APP_CATEGORIES", "devtools")

	cfg, err := Load()
	require.NoError(t, err, "load config")
	require.Len(t, cfg.OpenRouterAppCategories, 1, "unexpected OpenRouter categories")
	require.Equal(t, "devtools", cfg.OpenRouterAppCategories[0], "unexpected OpenRouter categories")
}

func TestLoadInsecureDevDefaultsProduceUsableSecretEncryptionKey(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_SECRET_ENCRYPTION_KEYS", "")
	t.Setenv("OMNARA_SECRET_ENCRYPTION_ACTIVE_KEY_ID", "")

	cfg, err := Load()
	require.NoError(t, err, "load config")
	keys, err := cfg.SecretEncryptionKeyMap()
	require.NoError(t, err, "secret encryption key map")
	key, ok := keys["dev-local"]
	require.True(t, ok, "expected dev-local key, got keys %+v", keys)
	require.Equal(t, "dev-local", cfg.SecretEncryptionActiveKeyID, "unexpected dev key config")
	require.Len(t, key, 32, "unexpected dev key config")
	skillKey, err := cfg.SkillDownloadSigningKeyBytes()
	require.NoError(t, err, "unexpected dev skill signing key")
	require.Len(t, skillKey, 32, "unexpected dev skill signing key")
}

func TestLoadMigrateIgnoresUnrelatedConfiguration(t *testing.T) {
	t.Setenv("OMNARA_DATABASE_URL", "postgres://example.invalid/omnara")
	t.Setenv("OMNARA_MIGRATIONS_DIR", "/tmp/migrations")
	t.Setenv("OMNARA_WORKER_CAPACITY", "not-an-int")
	t.Setenv("OMNARA_AUTH_CONNECTORS_JSON", "not-json")

	cfg, err := LoadMigrate()
	require.NoError(t, err, "load migrate config")
	require.NoError(t, cfg.ValidateMigrate(), "validate migrate")
	require.Equal(t, "postgres://example.invalid/omnara", cfg.DatabaseURL, "unexpected database url")
	require.Equal(t, "/tmp/migrations", cfg.MigrationsDir, "unexpected migrations dir")
	require.Equal(t, defaultMigrationTimeout, cfg.MigrationTimeout, "migration timeout")
}

func TestLoadMigrateUsesInsecureDevDefaults(t *testing.T) {
	t.Setenv("OMNARA_DATABASE_URL", "")
	t.Setenv("OMNARA_MIGRATIONS_DIR", "")
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")

	cfg, err := LoadMigrate()
	require.NoError(t, err, "load migrate config")
	require.Equal(t, defaultDevDatabaseURL, cfg.DatabaseURL, "unexpected database url")
	require.Equal(t, "migrations", cfg.MigrationsDir, "unexpected migrations dir")
}

func TestLoadMigrateParsesTimeout(t *testing.T) {
	t.Setenv("OMNARA_DATABASE_URL", "postgres://example.invalid/omnara")
	t.Setenv("OMNARA_MIGRATION_TIMEOUT", "12m30s")

	cfg, err := LoadMigrate()
	require.NoError(t, err, "load migrate config")
	if cfg.MigrationTimeout != 12*time.Minute+30*time.Second {
		t.Fatalf("migration timeout = %s", cfg.MigrationTimeout)
	}
}

func TestLoadMigrateRejectsInvalidTimeout(t *testing.T) {
	for _, value := range []string{"invalid", "0s", "-1s"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("OMNARA_MIGRATION_TIMEOUT", value)
			_, err := LoadMigrate()
			require.Error(t, err, "expected migration timeout error")
		})
	}
}

func TestBlobStoreDevDefaultsMatchCompose(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")

	cfg, err := Load()
	require.NoError(t, err, "load config")
	s3cfg := cfg.BlobStoreS3Config()
	if s3cfg.Bucket != "omnara" || s3cfg.Endpoint != "http://127.0.0.1:59000" || !s3cfg.UsePathStyle {
		t.Fatalf("unexpected dev blob defaults: %+v", s3cfg)
	}
	require.NoError(t, cfg.ValidateAPI(), "validate api with dev blob defaults")
}

func TestValidateAPIAuthEmailDriverGate(t *testing.T) {
	t.Setenv("OMNARA_DATABASE_URL", "postgres://example/db")
	t.Setenv("OMNARA_REDIS_URL", "redis://example:6379")
	t.Setenv("OMNARA_PUBLIC_URL", "https://app.example.com")
	t.Setenv("OMNARA_SECRET_ENCRYPTION_KEYS", testSecretEncryptionKeys())
	t.Setenv("OMNARA_SECRET_ENCRYPTION_ACTIVE_KEY_ID", "test-key")
	t.Setenv("OMNARA_SKILL_DOWNLOAD_SIGNING_KEY", testSkillDownloadSigningKey())
	t.Setenv("OMNARA_BLOB_S3_BUCKET", "omnara-prod")
	t.Setenv("OMNARA_MEMORY_DIR", t.TempDir())

	cfg, err := Load()
	require.NoError(t, err, "load config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "OMNARA_EMAIL_DRIVER") {
		t.Fatalf("expected auth email driver gate, got %v", err)
	}

	t.Setenv("OMNARA_AUTH_SIGNUP_ENABLED", "0")
	t.Setenv("OMNARA_AUTH_PASSWORD_RESET_ENABLED", "0")
	cfg, err = Load()
	require.NoError(t, err, "load config with auth disabled")
	require.NoError(t, cfg.ValidateAPI(), "validate api with auth disabled")
}

func TestValidateAPIEmailDrivers(t *testing.T) {
	t.Setenv("OMNARA_DATABASE_URL", "postgres://example/db")
	t.Setenv("OMNARA_REDIS_URL", "redis://example:6379")
	t.Setenv("OMNARA_PUBLIC_URL", "https://app.example.com")
	t.Setenv("OMNARA_SECRET_ENCRYPTION_KEYS", testSecretEncryptionKeys())
	t.Setenv("OMNARA_SECRET_ENCRYPTION_ACTIVE_KEY_ID", "test-key")
	t.Setenv("OMNARA_SKILL_DOWNLOAD_SIGNING_KEY", testSkillDownloadSigningKey())
	t.Setenv("OMNARA_BLOB_S3_BUCKET", "omnara-prod")
	t.Setenv("OMNARA_MEMORY_DIR", t.TempDir())

	t.Setenv("OMNARA_EMAIL_DRIVER", "console")
	cfg, err := Load()
	require.NoError(t, err, "load console config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "console") {
		t.Fatalf("expected console outside dev error, got %v", err)
	}

	t.Setenv("OMNARA_EMAIL_DRIVER", "smtp")
	cfg, err = Load()
	require.NoError(t, err, "load smtp config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "OMNARA_SMTP_ADDR") {
		t.Fatalf("expected missing smtp config error, got %v", err)
	}
	t.Setenv("OMNARA_SMTP_ADDR", "smtp.example.com:587")
	t.Setenv("OMNARA_EMAIL_FROM", "noreply@example.com")
	cfg, err = Load()
	require.NoError(t, err, "load complete smtp config")
	require.NoError(t, cfg.ValidateAPI(), "validate complete smtp config")
	t.Setenv("OMNARA_SMTP_REQUIRE_TLS", "false")
	cfg, err = Load()
	require.NoError(t, err, "load plaintext smtp config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "OMNARA_SMTP_REQUIRE_TLS") {
		t.Fatalf("expected smtp tls config error, got %v", err)
	}
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	cfg, err = Load()
	require.NoError(t, err, "load insecure plaintext smtp config")
	require.NoError(t, cfg.ValidateAPI(), "validate insecure plaintext smtp config")
}

func TestValidateAPIExternalEmailRequiresPublicURLInDev(t *testing.T) {
	tests := []struct {
		name   string
		driver string
	}{{name: "smtp", driver: "smtp"}, {name: "sendgrid", driver: "sendgrid"}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
			t.Setenv("OMNARA_PUBLIC_URL", "")
			t.Setenv("OMNARA_EMAIL_DRIVER", tt.driver)
			t.Setenv("OMNARA_EMAIL_FROM", "noreply@example.com")
			t.Setenv("OMNARA_SMTP_ADDR", "smtp.example.com:587")
			t.Setenv("SENDGRID_API_KEY", "sg-secret")

			cfg, err := Load()
			require.NoError(t, err, "load config")
			if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "OMNARA_PUBLIC_URL") {
				t.Fatalf("expected missing public URL error, got %v", err)
			}
		})
	}
}

func TestValidateAPITrustedProxyCIDRs(t *testing.T) {
	setProductionEnv(t)
	t.Setenv("OMNARA_TRUSTED_PROXY_CIDRS", "10.0.0.0/24, 192.0.2.0/24")

	cfg, err := Load()
	require.NoError(t, err, "load trusted proxy config")
	require.Len(t, cfg.TrustedProxyCIDRs, 2, "trusted proxy cidrs")
	require.NoError(t, cfg.ValidateAPI(), "validate trusted proxy config")
	t.Setenv("OMNARA_TRUSTED_PROXY_CIDRS", "not-a-cidr")
	cfg, err = Load()
	require.NoError(t, err, "load invalid trusted proxy config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "OMNARA_TRUSTED_PROXY_CIDRS") {
		t.Fatalf("expected trusted proxy config error, got %v", err)
	}
}

func TestLoadAPIRateLimitDefaults(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_API_RATE_LIMIT_READS_PER_HOUR", "")
	t.Setenv("OMNARA_API_RATE_LIMIT_WRITES_PER_HOUR", "")
	t.Setenv("OMNARA_API_RATE_LIMIT_BURST", "")
	cfg, err := Load()
	require.NoError(t, err, "load config")
	got := []int{cfg.APIRateLimitReadsPerHour, cfg.APIRateLimitWritesPerHour, cfg.APIRateLimitBurst}
	want := []int{100000, 50000, 1000}
	require.True(t, slices.Equal(got, want), "reads, writes, burst = %v, want %v", got, want)
}

func TestValidateAPIRateLimit(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	cases := []struct{ reads, writes, burst, wantErr string }{
		{reads: "10000", writes: "5000", burst: "100"},
		{reads: "0", writes: "0", burst: "1000000"},
		{reads: "-1", writes: "0", burst: "100", wantErr: "OMNARA_API_RATE_LIMIT_READS_PER_HOUR"},
		{reads: "0", writes: "-1", burst: "100", wantErr: "OMNARA_API_RATE_LIMIT_WRITES_PER_HOUR"},
		{reads: "10000", writes: "5000", burst: "1"},
		{reads: "10000", writes: "5000", burst: "0", wantErr: "OMNARA_API_RATE_LIMIT_BURST"},
		{reads: "10000", writes: "5000", burst: "1000001", wantErr: "OMNARA_API_RATE_LIMIT_BURST"},
	}
	for _, tc := range cases {
		t.Setenv("OMNARA_API_RATE_LIMIT_READS_PER_HOUR", tc.reads)
		t.Setenv("OMNARA_API_RATE_LIMIT_WRITES_PER_HOUR", tc.writes)
		t.Setenv("OMNARA_API_RATE_LIMIT_BURST", tc.burst)
		cfg, err := Load()
		require.NoError(t, err, "load %+v", tc)
		err = cfg.ValidateAPI()
		if (tc.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
			t.Fatalf("validate %+v error = %v", tc, err)
		}
	}
}

func TestLoadAuthConnectors(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_AUTH_CONNECTORS_JSON", `[
		{"slug":"google","kind":"oidc","display_name":"Google","issuer":"https://accounts.google.com","client_id":"google-client","client_secret":"google-secret"},
		{"slug":"github","kind":"github","display_name":"GitHub","client_id":"github-client","client_secret":"github-secret","enabled":false,"scopes":["read:user","user:email"]}
	]`)

	cfg, err := Load()
	require.NoError(t, err, "load config")
	require.Len(t, cfg.AuthConnectors, 2, "auth connectors")
	if cfg.AuthConnectors[0].Slug != "google" || !cfg.AuthConnectors[0].EnabledValue() {
		t.Fatalf("google connector = %+v", cfg.AuthConnectors[0])
	}
	require.Equal(t, identitystore.AuthConnectorEmailTrustPolicyNone, cfg.AuthConnectors[0].EmailTrustPolicy,
		"google email trust policy")
	if cfg.AuthConnectors[1].Slug != "github" || cfg.AuthConnectors[1].EnabledValue() {
		t.Fatalf("github connector = %+v", cfg.AuthConnectors[1])
	}
	require.Equal(t, identitystore.AuthConnectorEmailTrustPolicyVerifiedEmail, cfg.AuthConnectors[1].EmailTrustPolicy,
		"github email trust policy")
	if cfg.AuthConnectors[1].Issuer != "https://github.com" ||
		cfg.AuthConnectors[1].AuthorizationURL != "https://github.com/login/oauth/authorize" ||
		cfg.AuthConnectors[1].TokenURL != "https://github.com/login/oauth/access_token" ||
		cfg.AuthConnectors[1].UserinfoURL != "https://api.github.com/user" {
		t.Fatalf("github connector defaults = %+v", cfg.AuthConnectors[1])
	}
	require.NoError(t, cfg.ValidateAPI(), "validate api")
}

func TestValidateAPIAuthConnectorConfig(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_AUTH_CONNECTORS_JSON",
		`[{"slug":"bad","kind":"oidc","display_name":"Bad","client_id":"client","client_secret":"secret"}]`)
	cfg, err := Load()
	require.NoError(t, err, "load config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("expected issuer validation error, got %v", err)
	}

	t.Setenv("OMNARA_AUTH_CONNECTORS_JSON",
		`[{"slug":"bad","kind":"unknown","display_name":"Bad","client_id":"client","client_secret":"secret"}]`)
	cfg, err = Load()
	require.NoError(t, err, "load unknown connector config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "kind") {
		t.Fatalf("expected kind validation error, got %v", err)
	}

	t.Setenv("OMNARA_AUTH_CONNECTORS_JSON",
		`[{"slug":"Bad Slug","kind":"github","display_name":"Bad","client_id":"client","client_secret":"secret"}]`)
	cfg, err = Load()
	require.NoError(t, err, "load bad slug connector config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "slug") {
		t.Fatalf("expected slug validation error, got %v", err)
	}

	t.Setenv(
		"OMNARA_AUTH_CONNECTORS_JSON",
		`[{"slug":"bad","kind":"oidc","display_name":"Bad","issuer":"https://idp.example.com","client_id":"client","client_secret":"secret","email_trust_policy":"trust_me"}]`,
	)
	cfg, err = Load()
	require.NoError(t, err, "load bad trust policy connector config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "email_trust_policy") {
		t.Fatalf("expected email trust policy validation error, got %v", err)
	}

	t.Setenv(
		"OMNARA_AUTH_CONNECTORS_JSON",
		`[{"slug":"local","kind":"oidc","display_name":"Local","issuer":"http://idp.test","client_id":"client","client_secret":"secret"}]`,
	)
	cfg, err = Load()
	require.NoError(t, err, "load insecure connector config")
	require.NoError(t, cfg.ValidateAPI(), "insecure dev should allow http connector URLs")

	t.Setenv(
		"OMNARA_AUTH_CONNECTORS_JSON",
		`[{"slug":"manual-oidc","kind":"oidc","display_name":"Manual OIDC","issuer":"https://idp.example.com","authorization_url":"https://idp.example.com/auth","client_id":"client","client_secret":"secret"}]`,
	)
	cfg, err = Load()
	require.NoError(t, err, "load manual oidc connector config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "issuer discovery") {
		t.Fatalf("expected oidc discovery validation error, got %v", err)
	}

	t.Setenv(
		"OMNARA_AUTH_CONNECTORS_JSON",
		`[{"slug":"ghe","kind":"github","display_name":"GitHub Enterprise","issuer":"https://github.example.com","client_id":"client","client_secret":"secret"}]`,
	)
	cfg, err = Load()
	require.NoError(t, err, "load partial github connector config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "custom github connectors require") {
		t.Fatalf("expected github custom endpoint validation error, got %v", err)
	}

	t.Setenv("OMNARA_AUTH_CONNECTORS_JSON", `[
		{"slug":"github-oidc","kind":"oidc","display_name":"GitHub OIDC","issuer":"https://github.com","client_id":"oidc-client","client_secret":"oidc-secret"},
		{"slug":"github","kind":"github","display_name":"GitHub","client_id":"github-client","client_secret":"github-secret"}
	]`)
	cfg, err = Load()
	require.NoError(t, err, "load duplicate issuer connector config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "duplicate connector issuer") {
		t.Fatalf("expected duplicate connector issuer validation error, got %v", err)
	}
}

func TestValidateAPIAuthConnectorURLsRequireHTTPSOutsideDev(t *testing.T) {
	setProductionEnv(t)
	t.Setenv(
		"OMNARA_AUTH_CONNECTORS_JSON",
		`[{"slug":"remote","kind":"oidc","display_name":"Remote","issuer":"http://idp.example.com","client_id":"client","client_secret":"secret"}]`,
	)

	cfg, err := Load()
	require.NoError(t, err, "load remote connector config")
	if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("expected https connector URL validation error, got %v", err)
	}

	t.Setenv(
		"OMNARA_AUTH_CONNECTORS_JSON",
		`[{"slug":"local","kind":"oidc","display_name":"Local","issuer":"http://localhost:9999","client_id":"client","client_secret":"secret"}]`,
	)
	cfg, err = Load()
	require.NoError(t, err, "load localhost connector config")
	require.NoError(t, cfg.ValidateAPI(), "localhost connector URL should be allowed outside dev")
}

func TestMCPRegistrySnapshotPathConfiguration(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	cfg, err := Load()
	require.NoError(t, err)
	require.NoError(t, cfg.ValidateAPI(), "native absolute registry path")
	for _, path := range []string{"", "relative/mcp-registry.json"} {
		cfg.MCPRegistrySnapshotPath = path
		if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "OMNARA_MCP_REGISTRY_SNAPSHOT_PATH") {
			t.Fatalf("API accepted registry path %q: %v", path, err)
		}
	}
}

func TestSafetyIdentifierKeyBytes(t *testing.T) {
	if key, err := (Config{}).SafetyIdentifierKeyBytes(); key != nil || err != nil {
		t.Fatalf("unset safety identifier key = %v, err %v", key, err)
	}
	short := base64.StdEncoding.EncodeToString([]byte("short"))
	_, err := (Config{SafetyIdentifierKey: short}).SafetyIdentifierKeyBytes()
	require.Error(t, err, "expected short safety identifier key error")
	key, err := Config{SafetyIdentifierKey: testSkillDownloadSigningKey()}.SafetyIdentifierKeyBytes()
	require.NoError(t, err, "safety identifier key")
	require.Len(t, key, 32, "safety identifier key")
}

func TestValidateSkillDownloadSigningKey(t *testing.T) {
	config := Config{}
	err := validateSkillDownloadSigningKeyConfig(config)
	require.Error(t, err, "missing skill signing key error")
	require.Contains(t, err.Error(), "OMNARA_SKILL_DOWNLOAD_SIGNING_KEY", "missing skill signing key error")
	config.SkillDownloadSigningKey = base64.StdEncoding.EncodeToString([]byte("short"))
	err = validateSkillDownloadSigningKeyConfig(config)
	require.Error(t, err, "short skill signing key error")
	require.Contains(t, err.Error(), "decode to 32 bytes", "short skill signing key error")
	config.SkillDownloadSigningKey = testSkillDownloadSigningKey()
	require.NoError(t, validateSkillDownloadSigningKeyConfig(config), "valid skill signing key rejected")
}

func TestLoadDaemonReleaseOverride(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv(DaemonReleaseURLEnv, "http://localhost:9090/omnarad/latest")

	cfg, err := Load()
	require.NoError(t, err, "load config")
	require.NoError(t, cfg.ValidateAPI(), "validate api")
	require.Equal(t, "http://localhost:9090/omnarad/latest", cfg.DaemonReleaseURL, "daemon release url")
}

func TestDaemonDownloadURLs(t *testing.T) {
	for _, test := range []struct {
		releaseURL string
		extraHosts string
		want       []string
	}{
		{releaseURL: DefaultDaemonReleaseURL, want: []string{"https://releases.omnara.com/omnarad/"}},
		{
			releaseURL: "https://github.com/omnara-ai/omnara/releases/download/omnarad-stable/",
			extraHosts: "release-assets.githubusercontent.com, downloads.example.test",
			want: []string{
				"https://github.com/omnara-ai/omnara/releases/download/",
				"https://release-assets.githubusercontent.com/",
				"https://downloads.example.test/",
			},
		},
		{releaseURL: "https://releases.example.test", want: []string{"https://releases.example.test/"}},
	} {
		t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
		t.Setenv(DaemonReleaseURLEnv, test.releaseURL)
		t.Setenv(DaemonExtraDownloadHostsEnv, test.extraHosts)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if got := cfg.DaemonDownloadURLs(); !slices.Equal(got, test.want) {
			t.Fatalf("download URLs for %q = %q, want %q", test.releaseURL, got, test.want)
		}
		for name, validate := range map[string]func() error{
			"api": cfg.ValidateAPI, "worker": cfg.ValidateWorker, "maintenance": cfg.ValidateMaintenance,
		} {
			if err := validate(); err != nil {
				t.Fatalf("%s validation for %q: %v", name, test.releaseURL, err)
			}
		}
	}
}

func TestDaemonExtraDownloadHostsMustBeHostnames(t *testing.T) {
	for _, host := range []string{"https://downloads.example.test", "downloads.example.test:8443",
		"downloads.example.test/omnarad", "*.example.test", "user@downloads.example.test"} {
		t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
		t.Setenv(DaemonExtraDownloadHostsEnv, host)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		for name, validate := range map[string]func() error{
			"api": cfg.ValidateAPI, "worker": cfg.ValidateWorker, "maintenance": cfg.ValidateMaintenance,
		} {
			if err := validate(); err == nil || !strings.Contains(err.Error(), DaemonExtraDownloadHostsEnv) {
				t.Fatalf("%s validation for %q = %v, want %s error", name, host, err, DaemonExtraDownloadHostsEnv)
			}
		}
	}
}

func TestValidateAPIRejectsInvalidDaemonReleaseURL(t *testing.T) {
	tests := []struct {
		name       string
		releaseURL string
	}{
		{name: "invalid release url", releaseURL: "not-a-url"},
		{name: "release url credentials", releaseURL: "https://user:pass@releases.omnara.test/omnarad"},
		{name: "release url fragment", releaseURL: "https://releases.omnara.test/omnarad#current"},
		{name: "release url empty fragment", releaseURL: "https://releases.omnara.test/omnarad#"},
		{name: "release url empty port", releaseURL: "https://releases.omnara.test:/omnarad"},
		{name: "release url invalid port", releaseURL: "https://releases.omnara.test:65536/omnarad"},
		{name: "release url query", releaseURL: "https://releases.omnara.test/omnarad?channel=stable"},
		{name: "release url malformed query", releaseURL: "https://releases.omnara.test/omnarad?channel=stable&"},
		{name: "remote http release url", releaseURL: "http://releases.omnara.test/omnarad"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
			t.Setenv(DaemonReleaseURLEnv, tt.releaseURL)
			cfg, err := Load()
			require.NoError(t, err, "load config")
			require.Error(t, cfg.ValidateAPI(), "expected invalid daemon release URL error")
		})
	}
}

func TestValidateAPIAcceptsPublicURL(t *testing.T) {
	tests := []struct {
		name       string
		billingURL string
		wantErr    bool
	}{
		{name: "billing url unset"},
		{name: "billing url https with path", billingURL: "https://billing.example.com/credits"},
		{name: "billing url http outside localhost", billingURL: "http://billing.example.com", wantErr: true},
		{
			name:       "billing url query parameters",
			billingURL: "https://billing.example.com/credits?plan=pro",
			wantErr:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setProductionEnv(t)
			t.Setenv("OMNARA_BILLING_URL", tt.billingURL)

			cfg, err := Load()
			require.NoError(t, err, "load config")
			err = cfg.ValidateAPI()
			if tt.wantErr && err == nil {
				t.Fatal("expected billing URL validation error")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("validate api: %v", err)
			}
		})
	}
}

func TestValidateAPIValidatesWebServingConfig(t *testing.T) {
	tests := []struct {
		name    string
		mode    string
		wantErr bool
	}{
		{name: "disabled default"},
		{name: "embedded", mode: string(WebServingEmbedded)},
		{name: "disabled", mode: string(WebServingDisabled)},
		{name: "filesystem is not a public mode", mode: "filesystem", wantErr: true},
		{name: "invalid mode", mode: "assets", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
			t.Setenv("OMNARA_WEB_SERVING", tt.mode)
			cfg, err := Load()
			require.NoError(t, err, "load config")
			err = cfg.ValidateAPI()
			if tt.wantErr && err == nil {
				t.Fatal("expected web serving config to fail")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("expected web serving config to pass: %v", err)
			}
		})
	}
}

func testSecretEncryptionKeys() string {
	return `{"test-key":"` + base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")) + `"}`
}

func testSkillDownloadSigningKey() string {
	return base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
}

func setProductionEnv(t *testing.T) {
	t.Helper()
	t.Setenv("OMNARA_DATABASE_URL", "postgres://example/db")
	t.Setenv("OMNARA_REDIS_URL", "redis://example:6379")
	t.Setenv("OMNARA_PUBLIC_URL", "https://app.example.com")
	t.Setenv("OMNARA_SECRET_ENCRYPTION_KEYS", testSecretEncryptionKeys())
	t.Setenv("OMNARA_SECRET_ENCRYPTION_ACTIVE_KEY_ID", "test-key")
	t.Setenv("OMNARA_SKILL_DOWNLOAD_SIGNING_KEY", testSkillDownloadSigningKey())
	t.Setenv("OMNARA_BLOB_S3_BUCKET", "omnara-prod")
	t.Setenv("OMNARA_MEMORY_DIR", t.TempDir())
	t.Setenv("OMNARA_EMAIL_DRIVER", "smtp")
	t.Setenv("OMNARA_SMTP_ADDR", "smtp.example.com:587")
	t.Setenv("OMNARA_EMAIL_FROM", "noreply@example.com")
}

func errorMatches(err error, want string) bool {
	if want == "" {
		return err == nil
	}
	return err != nil && strings.Contains(err.Error(), want)
}

func TestValidateProductionConfig(t *testing.T) {
	type env = map[string]string
	api, worker, maintenance := Config.ValidateAPI, Config.ValidateWorker, Config.ValidateMaintenance
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	httpsAPI := "https://api.example.com/v1"
	tests := []struct {
		name     string
		validate func(Config) error
		env      env
		wantErr  string
	}{
		{"api", api, nil, ""},
		{"worker", worker, nil, ""},
		{"maintenance", maintenance, nil, ""},
		{"api port", api, env{"OMNARA_API_ADDR": ":99999"}, "invalid port in OMNARA_API_ADDR"},
		{"api metrics port", api, env{"OMNARA_API_METRICS_ADDR": ":99999"}, "invalid port in OMNARA_API_METRICS_ADDR"},
		{"api database url", api, env{"OMNARA_DATABASE_URL": ""}, "OMNARA_DATABASE_URL is required"},
		{"api redis url", api, env{"OMNARA_REDIS_URL": ""}, "OMNARA_REDIS_URL is required"},
		{"api public url", api, env{"OMNARA_PUBLIC_URL": ""}, "OMNARA_PUBLIC_URL is required outside"},
		{"api localhost public url", api, env{"OMNARA_PUBLIC_URL": "http://localhost:5173"}, ""},
		{"api http public url", api, env{"OMNARA_PUBLIC_URL": "http://app.example.com", "OMNARA_PUBLIC_API_URL": httpsAPI},
			"OMNARA_PUBLIC_URL must use https"},
		{"api relative public url", api, env{"OMNARA_PUBLIC_URL": "app.example.com", "OMNARA_PUBLIC_API_URL": httpsAPI},
			"OMNARA_PUBLIC_URL must be an absolute URL"},
		{"api public url path", api,
			env{"OMNARA_PUBLIC_URL": "https://app.example.com/app", "OMNARA_PUBLIC_API_URL": httpsAPI},
			"OMNARA_PUBLIC_URL must be an origin"},
		{"api public url credentials", api,
			env{"OMNARA_PUBLIC_URL": "https://user@app.example.com", "OMNARA_PUBLIC_API_URL": httpsAPI},
			"OMNARA_PUBLIC_URL must be an origin"},
		{"api http public api url", api, env{"OMNARA_PUBLIC_API_URL": "http://api.example.com/v1"},
			"OMNARA_PUBLIC_API_URL must use https"},
		{"api secret encryption", api, env{"OMNARA_SECRET_ENCRYPTION_KEYS": "", "OMNARA_SECRET_ENCRYPTION_ACTIVE_KEY_ID": ""},
			"OMNARA_SECRET_ENCRYPTION_KEYS and OMNARA_SECRET_ENCRYPTION_ACTIVE_KEY_ID are required"},
		{"api secret encryption keys", api, env{"OMNARA_SECRET_ENCRYPTION_KEYS": ""},
			"OMNARA_SECRET_ENCRYPTION_KEYS is required when"},
		{"api active secret encryption key", api, env{"OMNARA_SECRET_ENCRYPTION_ACTIVE_KEY_ID": ""},
			"OMNARA_SECRET_ENCRYPTION_ACTIVE_KEY_ID is required when"},
		{"api active secret encryption key in dev", api,
			env{"OMNARA_ALLOW_INSECURE_DEV_DEFAULTS": "1", "OMNARA_SECRET_ENCRYPTION_ACTIVE_KEY_ID": ""},
			"OMNARA_SECRET_ENCRYPTION_ACTIVE_KEY_ID is required when"},
		{"api short secret encryption key", api,
			env{"OMNARA_SECRET_ENCRYPTION_KEYS": `{"test-key":"` + base64.StdEncoding.EncodeToString([]byte("short")) + `"}`},
			"must decode to 32 bytes"},
		{"api secret encryption key ring", api, env{"OMNARA_SECRET_ENCRYPTION_KEYS": "not-json"}, "must be a JSON object"},
		{"api unknown active secret encryption key", api, env{"OMNARA_SECRET_ENCRYPTION_ACTIVE_KEY_ID": "missing"},
			"is not present in OMNARA_SECRET_ENCRYPTION_KEYS"},
		{"api duplicate secret encryption keys", api,
			env{
				"OMNARA_SECRET_ENCRYPTION_KEYS":          `{"key-a":"` + key + `","key-b":"` + key + `"}`,
				"OMNARA_SECRET_ENCRYPTION_ACTIVE_KEY_ID": "key-a",
			},
			"duplicates key material"},
		{"api skill signing key", api, env{"OMNARA_SKILL_DOWNLOAD_SIGNING_KEY": ""},
			"OMNARA_SKILL_DOWNLOAD_SIGNING_KEY is required"},
		{"api blob bucket", api, env{"OMNARA_BLOB_S3_BUCKET": ""}, "OMNARA_BLOB_S3_BUCKET is required"},
		{"api blob endpoint scheme", api, env{"OMNARA_BLOB_S3_ENDPOINT": "ftp://blobs.example.com"},
			"OMNARA_BLOB_S3_ENDPOINT must use http or https"},
		{"api http blob endpoint", api, env{"OMNARA_BLOB_S3_ENDPOINT": "http://blobs.example.com"},
			"OMNARA_BLOB_S3_ENDPOINT must use https"},
		{"api localhost blob endpoint", api, env{"OMNARA_BLOB_S3_ENDPOINT": "http://localhost:9000"}, ""},
		{"api blob access key id", api, env{"OMNARA_BLOB_S3_ACCESS_KEY_ID": "only-id"},
			"OMNARA_BLOB_S3_ACCESS_KEY_ID and OMNARA_BLOB_S3_SECRET_ACCESS_KEY"},
		{"api email driver", api, env{"OMNARA_EMAIL_DRIVER": "pigeon"}, "OMNARA_EMAIL_DRIVER must be one of"},
		{"worker ignores api port", worker, env{"OMNARA_API_ADDR": ":99999"}, ""},
		{"worker metrics port", worker, env{"OMNARA_WORKER_METRICS_ADDR": ":99999"},
			"invalid port in OMNARA_WORKER_METRICS_ADDR"},
		{"worker event webhook concurrency", worker, env{"OMNARA_WORKER_EVENT_WEBHOOK_CONCURRENCY": "0"},
			"OMNARA_WORKER_EVENT_WEBHOOK_CONCURRENCY must be positive"},
		{"worker capacity", worker, env{"OMNARA_WORKER_CAPACITY": "0"}, "OMNARA_WORKER_CAPACITY must be positive"},
		{"worker claim concurrency", worker, env{"OMNARA_WORKER_CLAIM_CONCURRENCY": "0"},
			"OMNARA_WORKER_CLAIM_CONCURRENCY must be positive"},
		{"worker async tool capacity", worker, env{"OMNARA_WORKER_ASYNC_TOOL_CAPACITY": "0"},
			"OMNARA_WORKER_ASYNC_TOOL_CAPACITY must be positive"},
		{"worker background tool capacity", worker, env{"OMNARA_WORKER_BACKGROUND_TOOL_CAPACITY": "0"},
			"OMNARA_WORKER_BACKGROUND_TOOL_CAPACITY must be positive"},
		{"worker drain timeout", worker, env{"OMNARA_WORKER_DRAIN_TIMEOUT": "-1s"},
			"OMNARA_WORKER_DRAIN_TIMEOUT must be non-negative"},
		{"worker database url", worker, env{"OMNARA_DATABASE_URL": ""}, "OMNARA_DATABASE_URL is required"},
		{"worker redis url", worker, env{"OMNARA_REDIS_URL": ""}, "OMNARA_REDIS_URL is required"},
		{"worker public url", worker, env{"OMNARA_PUBLIC_URL": ""}, "OMNARA_PUBLIC_URL is required outside"},
		{"worker blob bucket", worker, env{"OMNARA_BLOB_S3_BUCKET": ""}, "OMNARA_BLOB_S3_BUCKET is required"},
		{"worker skill signing key", worker, env{"OMNARA_SKILL_DOWNLOAD_SIGNING_KEY": ""},
			"OMNARA_SKILL_DOWNLOAD_SIGNING_KEY is required"},
		{"maintenance metrics port", maintenance, env{"OMNARA_MAINTENANCE_METRICS_ADDR": ":99999"},
			"invalid port in OMNARA_MAINTENANCE_METRICS_ADDR"},
		{"maintenance database url", maintenance, env{"OMNARA_DATABASE_URL": ""}, "OMNARA_DATABASE_URL is required"},
		{"maintenance redis url", maintenance, env{"OMNARA_REDIS_URL": ""}, "OMNARA_REDIS_URL is required"},
		{"maintenance public url", maintenance, env{"OMNARA_PUBLIC_URL": ""}, "OMNARA_PUBLIC_URL is required outside"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setProductionEnv(t)
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			cfg, err := Load()
			require.NoError(t, err, "load config")
			err = tt.validate(cfg)
			require.True(t, errorMatches(err, tt.wantErr), "validate error = %v, want %q", err, tt.wantErr)
		})
	}
}

func TestLoadExplicitSettings(t *testing.T) {
	title := strings.Repeat("a", 1024)
	tests := []struct {
		name string
		env  map[string]string
		got  func(Config) any
		want any
	}{
		{"worker capacity", map[string]string{"OMNARA_WORKER_CAPACITY": "8"},
			func(c Config) any { return c.WorkerCapacity }, 8},
		{"claim concurrency", map[string]string{"OMNARA_WORKER_CLAIM_CONCURRENCY": "2"},
			func(c Config) any { return c.WorkerClaimConcurrency }, 2},
		{"async tool capacity", map[string]string{"OMNARA_WORKER_ASYNC_TOOL_CAPACITY": "64"},
			func(c Config) any { return c.WorkerAsyncToolCapacity }, 64},
		{"background tool capacity", map[string]string{"OMNARA_WORKER_BACKGROUND_TOOL_CAPACITY": "16"},
			func(c Config) any { return c.WorkerBackgroundToolCapacity }, 16},
		{"event webhook concurrency", map[string]string{"OMNARA_WORKER_EVENT_WEBHOOK_CONCURRENCY": "16"},
			func(c Config) any { return c.WorkerEventWebhookConcurrency }, 16},
		{"per-org event webhook concurrency", map[string]string{"OMNARA_EVENT_WEBHOOK_PER_ORG_CONCURRENCY": "7"},
			func(c Config) any { return c.EventWebhookPerOrgConcurrency }, 7},
		{"drain timeout", map[string]string{"OMNARA_WORKER_DRAIN_TIMEOUT": "45s"},
			func(c Config) any { return c.WorkerDrainTimeout }, 45 * time.Second},
		{"zero drain timeout", map[string]string{"OMNARA_WORKER_DRAIN_TIMEOUT": "0s"},
			func(c Config) any { return c.WorkerDrainTimeout }, time.Duration(0)},
		{"maintenance interval", map[string]string{"OMNARA_MAINTENANCE_INTERVAL": "2s"},
			func(c Config) any { return c.MaintenanceInterval }, 2 * time.Second},
		{"zero daemon socket drain jitter", map[string]string{"OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_JITTER": "0s"},
			func(c Config) any { return c.DaemonSocketFallbackDrainJitter }, time.Duration(0)},
		{"daemon socket drain jitter equal to interval", map[string]string{
			"OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_INTERVAL": "2s", "OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_JITTER": "2s",
		}, func(c Config) any { return c.DaemonSocketFallbackDrainJitter }, 2 * time.Second},
		{"longest openrouter app title", map[string]string{"OMNARA_OPENROUTER_APP_TITLE": title},
			func(c Config) any { return c.OpenRouterAppTitle }, title},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			cfg, err := Load()
			require.NoError(t, err, "load config")
			if got := tt.got(cfg); got != tt.want {
				t.Fatalf("loaded %v, want %v", got, tt.want)
			}
			require.NoError(t, cfg.ValidateWorker(), "validate worker")
			require.NoError(t, cfg.ValidateMaintenance(), "validate maintenance")
		})
	}
}

func TestLoadRejectsInvalidSettings(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"zero daemon socket drain interval", map[string]string{
			"OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_INTERVAL": "0s", "OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_JITTER": "0s",
		}, "OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_INTERVAL must be positive"},
		{"unparseable daemon socket drain interval",
			map[string]string{"OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_INTERVAL": "soon"},
			"parse OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_INTERVAL"},
		{"negative daemon socket drain jitter", map[string]string{"OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_JITTER": "-1s"},
			"OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_JITTER must be non-negative"},
		{"unparseable daemon socket drain jitter", map[string]string{"OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_JITTER": "later"},
			"parse OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_JITTER"},
		{"daemon socket drain jitter above interval", map[string]string{
			"OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_INTERVAL": "1s", "OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_JITTER": "3s",
		}, "must be less than or equal to OMNARA_DAEMON_SOCKET_FALLBACK_DRAIN_INTERVAL"},
		{"unparseable drain timeout", map[string]string{"OMNARA_WORKER_DRAIN_TIMEOUT": "100"},
			"parse OMNARA_WORKER_DRAIN_TIMEOUT"},
		{"zero maintenance interval", map[string]string{"OMNARA_MAINTENANCE_INTERVAL": "0s"},
			"OMNARA_MAINTENANCE_INTERVAL must be positive"},
		{"openrouter site url", map[string]string{"OMNARA_OPENROUTER_SITE_URL": "omnara.com"},
			"OMNARA_OPENROUTER_SITE_URL must be an absolute URL"},
		{"openrouter app title", map[string]string{"OMNARA_OPENROUTER_APP_TITLE": strings.Repeat("a", 1025)},
			"OMNARA_OPENROUTER_APP_TITLE cannot exceed 1024 characters"},
		{"openrouter app categories", map[string]string{"OMNARA_OPENROUTER_APP_CATEGORIES": "a,b,c"},
			"OMNARA_OPENROUTER_APP_CATEGORIES may contain at most 2 categories"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			_, err := Load()
			require.True(t, errorMatches(err, tt.wantErr), "load error = %v, want %q", err, tt.wantErr)
		})
	}
}

func TestValidateMigrate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{"valid", Config{
			DatabaseURL: "postgres://example/db", MigrationsDir: "migrations", MigrationTimeout: time.Minute,
		}, ""},
		{"database url", Config{MigrationsDir: "migrations", MigrationTimeout: time.Minute}, "OMNARA_DATABASE_URL"},
		{"migrations dir", Config{DatabaseURL: "postgres://example/db", MigrationsDir: " ", MigrationTimeout: time.Minute},
			"OMNARA_MIGRATIONS_DIR"},
		{"timeout", Config{DatabaseURL: "postgres://example/db", MigrationsDir: "migrations"}, "OMNARA_MIGRATION_TIMEOUT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.ValidateMigrate()
			require.True(t, errorMatches(err, tt.wantErr), "validate migrate error = %v, want %q", err, tt.wantErr)
		})
	}
}

func TestValidateWorkerRejectsInvalidEventWebhookPerOrgConcurrency(t *testing.T) {
	for _, value := range []string{"0", "-1", "invalid"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
			t.Setenv("OMNARA_EVENT_WEBHOOK_PER_ORG_CONCURRENCY", value)
			cfg, err := Load()
			if err == nil {
				err = cfg.ValidateWorker()
			}
			if err == nil || !strings.Contains(err.Error(), "OMNARA_EVENT_WEBHOOK_PER_ORG_CONCURRENCY") {
				t.Fatalf("expected invalid per-org event webhook concurrency error, got %v", err)
			}
		})
	}
}

func TestWorkerInboxCapacity(t *testing.T) {
	for _, value := range []string{"1", "4", "100", "0", "-1", "101", "not-an-int"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
			t.Setenv("OMNARA_WORKER_INBOX_CAPACITY", value)
			cfg, err := Load()
			if value == "not-an-int" {
				require.Error(t, err, "expected invalid integer error")
				return
			}
			require.NoError(t, err)
			err = cfg.ValidateWorker()
			valid := value == "1" || value == "4" || value == "100"
			if valid && err != nil {
				t.Fatal(err)
			}
			if !valid && err == nil {
				t.Fatal("expected capacity bounds error")
			}
			if valid && fmt.Sprint(cfg.WorkerInboxCapacity) != value {
				t.Fatalf("capacity = %d, want %s", cfg.WorkerInboxCapacity, value)
			}
		})
	}
}

func TestWorkerDiscordCapacity(t *testing.T) {
	for _, value := range []string{"0", "1", "128"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
			t.Setenv("OMNARA_WORKER_DISCORD_CAPACITY", value)
			cfg, err := Load()
			require.NoError(t, err)
			err = cfg.ValidateWorker()
			require.Equal(t, value == "0", err != nil, "capacity %s: %v", value, err)
			require.Equal(t, value, fmt.Sprint(cfg.WorkerDiscordCapacity), "capacity = %d", cfg.WorkerDiscordCapacity)
		})
	}
}

func TestMemoryDirectoryConfiguration(t *testing.T) {
	t.Setenv("OMNARA_ALLOW_INSECURE_DEV_DEFAULTS", "1")
	t.Setenv("OMNARA_MEMORY_DIR", "")
	cfg, err := Load()
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(cfg.MemoryDir), "development memory directory is not absolute: %q", cfg.MemoryDir)
	for _, dir := range []string{"", "relative/memory"} {
		cfg.MemoryDir = dir
		if err := cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "OMNARA_MEMORY_DIR") {
			t.Fatalf("API accepted memory directory %q: %v", dir, err)
		}
		if err := cfg.ValidateWorker(); err == nil || !strings.Contains(err.Error(), "OMNARA_MEMORY_DIR") {
			t.Fatalf("worker accepted memory directory %q: %v", dir, err)
		}
		if err := cfg.ValidateMaintenance(); err == nil || !strings.Contains(err.Error(), "OMNARA_MEMORY_DIR") {
			t.Fatalf("maintenance accepted memory directory %q: %v", dir, err)
		}
	}
	t.Setenv("OMNARA_MEMORY_DIR", t.TempDir())
	cfg, err = Load()
	require.NoError(t, err)
	require.NoError(t, cfg.ValidateAPI())
	require.NoError(t, cfg.ValidateWorker())
	require.NoError(t, cfg.ValidateMaintenance())
}
