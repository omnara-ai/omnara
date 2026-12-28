package mcp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/sigv4"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/textutil"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

const (
	InitializeMaxAttempts       = 3
	maxInitializationErrorRunes = 2_000
)

type Manager struct {
	Execution            *executionstore.Store
	Secrets              *secretstore.Store
	Client               Client
	Backoff              func(attempt int) time.Duration
	SigV4CredentialCache *sigv4.CredentialCache

	OAuthHTTPClient *http.Client

	OAuthRefreshLeaseTTL time.Duration
	OAuthRefreshWait     func(attempt int) time.Duration
	OAuthRefreshMaxWaits int

	DeferLegacySessions    bool
	CatalogRefreshLeaseTTL time.Duration
	CatalogRefreshWait     func(attempt int) time.Duration
	CatalogRefreshMaxWaits int
	CatalogMinFreshness    time.Duration

	Now func() time.Time
}

type ConnectionResult struct {
	Conn    executionstore.MCPConnectionRecord
	Changed bool
	Ready   bool
}

type InitializationError struct {
	Cause    error
	Recorded bool
	Err      error
}

func (e *InitializationError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *InitializationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func InitializationCause(err error) error {
	var initErr *InitializationError
	if errors.As(err, &initErr) {
		return initErr.Cause
	}
	return nil
}

func InitializationRecorded(err error) bool {
	var initErr *InitializationError
	return errors.As(err, &initErr) && initErr.Recorded
}

type ConnectionTrigger uint8

const (
	TriggerTurnStart ConnectionTrigger = iota + 1
	TriggerTurnResume
	TriggerTurnContinue
	TriggerSessionOpen
)

func (m Manager) EnsureConnection(
	ctx context.Context,
	orgID, projectID, agentID uuid.UUID,
	conn executionstore.MCPConnectionRecord,
	server agentconfig.RuntimeMCPServer,
	trigger ConnectionTrigger,
) (ConnectionResult, error) {
	if trigger == TriggerSessionOpen {
		m.DeferLegacySessions = false
		trigger = TriggerTurnStart
	}
	if conn.SessionDeferred && trigger == TriggerTurnStart {
		input := ToolCallInput{OrgID: orgID, ProjectID: projectID, AgentID: agentID, Conn: conn, Server: server}
		if m.DeferLegacySessions && conn.State == executionstore.MCPConnectionStateReady &&
			m.deferredCatalogFresh(ctx, input) {
			return ConnectionResult{Conn: conn, Ready: true}, nil
		}
		return m.openDeferredSession(ctx, input, m.DeferLegacySessions)
	}
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	switch conn.State {
	case executionstore.MCPConnectionStateInitializing, executionstore.MCPConnectionStateExpired:
		return m.initializePending(ctx, orgID, projectID, agentID, conn, server)
	case executionstore.MCPConnectionStateFailed:
		if trigger == TriggerTurnStart {
			return m.initializePending(ctx, orgID, projectID, agentID, conn, server)
		}
	case executionstore.MCPConnectionStateReady:
		if trigger == TriggerTurnContinue {
			break
		}
		if !conn.UsesCatalog() {
			return m.refreshExpired(ctx, orgID, projectID, agentID, conn, server)
		}
		if trigger == TriggerTurnStart {
			return m.refreshReadyOrMarkFailed(ctx, orgID, projectID, agentID, conn, server)
		}
	}
	return ConnectionResult{Conn: conn, Ready: conn.State == executionstore.MCPConnectionStateReady}, nil
}

func (m Manager) refreshReadyOrMarkFailed(
	ctx context.Context,
	orgID, projectID, agentID uuid.UUID,
	conn executionstore.MCPConnectionRecord,
	server agentconfig.RuntimeMCPServer,
) (ConnectionResult, error) {
	result, err := m.refreshReadyCatalog(ctx, orgID, projectID, agentID, conn, server)
	var initErr *InitializationError
	if err == nil || errors.As(err, &initErr) {
		return result, err
	}
	return m.markConnectionFailed(ctx, projectID, agentID, conn, err, false)
}

func (m Manager) initializePending(
	ctx context.Context,
	orgID, projectID, agentID uuid.UUID,
	conn executionstore.MCPConnectionRecord,
	server agentconfig.RuntimeMCPServer,
) (ConnectionResult, error) {
	begun, changed, err := m.Execution.BeginMCPConnectionInitialization(ctx, projectID, agentID, conn.ID)
	if err != nil {
		return ConnectionResult{}, err
	}
	if !changed {
		return ConnectionResult{}, nil
	}
	canDefer := m.DeferLegacySessions && begun.Generation == 1 &&
		conn.State == executionstore.MCPConnectionStateInitializing
	result, err := m.initializeOrMarkFailed(ctx, orgID, projectID, agentID, begun, server, canDefer)
	result.Changed = true
	return result, err
}

func (m Manager) refreshExpired(
	ctx context.Context,
	orgID, projectID, agentID uuid.UUID,
	conn executionstore.MCPConnectionRecord,
	server agentconfig.RuntimeMCPServer,
) (ConnectionResult, error) {
	expired, changed, err := m.Execution.MarkMCPConnectionExpired(
		ctx,
		projectID,
		agentID,
		conn.ID,
		conn.Generation,
	)
	if err != nil {
		return ConnectionResult{}, err
	}
	if !changed {
		ready, err := m.readyConnectionByID(ctx, projectID, agentID, conn.ID)
		return ConnectionResult{Conn: ready, Ready: true}, err
	}
	begun, changed, err := m.Execution.BeginMCPConnectionInitialization(ctx, projectID, agentID, expired.ID)
	if err != nil {
		return ConnectionResult{}, err
	}
	if !changed {
		ready, err := m.readyConnectionByID(ctx, projectID, agentID, conn.ID)
		return ConnectionResult{Conn: ready, Ready: true}, err
	}
	result, err := m.initializeOrMarkFailed(ctx, orgID, projectID, agentID, begun, server, false)
	result.Changed = true
	return result, err
}

func (m Manager) initializeOrMarkFailed(
	ctx context.Context,
	orgID, projectID, agentID uuid.UUID,
	conn executionstore.MCPConnectionRecord,
	server agentconfig.RuntimeMCPServer,
	canDefer bool,
) (ConnectionResult, error) {
	ready, cause := m.initializeWithRetry(ctx, orgID, projectID, agentID, conn, server, canDefer)
	if cause == nil {
		return boundCatalogResult(ready)
	}
	if errors.Is(ctx.Err(), context.Canceled) || (conn.SessionDeferred && ctx.Err() != nil) {
		return ConnectionResult{}, cause
	}
	return m.markConnectionFailed(ctx, projectID, agentID, conn, cause, true)
}

func (m Manager) markConnectionFailed(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	conn executionstore.MCPConnectionRecord,
	cause error,
	initializing bool,
) (ConnectionResult, error) {
	if errors.Is(cause, ErrConnectionConfigChanged) {
		return ConnectionResult{}, cause
	}
	ctx, cancel := failureRecordContext(ctx)
	defer cancel()
	mark := m.Execution.MarkMCPConnectionFailed
	if initializing {
		mark = m.Execution.MarkMCPConnectionInitializationFailed
	}
	message, retryable := InitializationDiagnostic(cause)
	failed, markErr := mark(ctx, projectID, agentID, conn.ID, conn.Generation, message, retryable)
	if initializing && errors.Is(markErr, storeerr.ErrStateTransitionConflict) {
		current, found, err := m.Execution.GetMCPConnectionByID(ctx, projectID, agentID, conn.ID)
		switch {
		case err != nil || !found || current.ConfigHash != conn.ConfigHash:
		case current.State == executionstore.MCPConnectionStateReady && !conn.SessionDeferred:
			return ConnectionResult{Conn: current, Ready: true}, nil
		case current.State == executionstore.MCPConnectionStateFailed && current.Generation == conn.Generation:
			return recordedConnectionFailure(current)
		}
	}
	if markErr != nil {
		return ConnectionResult{}, &InitializationError{
			Cause:    cause,
			Recorded: false,
			Err:      fmt.Errorf("%w: %w", cause, markErr),
		}
	}
	return ConnectionResult{Conn: failed, Changed: true}, &InitializationError{Cause: cause, Recorded: true, Err: cause}
}

func boundCatalogResult(conn executionstore.MCPConnectionRecord) (ConnectionResult, error) {
	// Another worker can record a refresh failure between reading the catalog and binding it.
	if conn.State == executionstore.MCPConnectionStateFailed {
		return recordedConnectionFailure(conn)
	}
	return ConnectionResult{Conn: conn, Changed: true, Ready: conn.State == executionstore.MCPConnectionStateReady}, nil
}

func recordedConnectionFailure(conn executionstore.MCPConnectionRecord) (ConnectionResult, error) {
	cause := ErrInternal
	if conn.InitializeError != "" {
		cause = &recordedInitializationError{message: conn.InitializeError, retryable: conn.InitRetryable}
	}
	return ConnectionResult{Conn: conn, Changed: true}, &InitializationError{Cause: cause, Recorded: true, Err: cause}
}

func InitializationDiagnostic(cause error) (string, bool) {
	if cause == nil {
		return "", false
	}
	if errors.Is(cause, ErrInternal) || errors.Is(cause, ErrStoreTimeout) {
		return "", true
	}
	return sanitizeInitializationError(cause.Error()), IsRetryableConnectionFailure(cause)
}

func sanitizeInitializationError(value string) string {
	value = strings.ToValidUTF8(value, "\uFFFD")
	value = strings.ReplaceAll(value, "\x00", "")
	return textutil.TruncateRunes(strings.TrimSpace(value), maxInitializationErrorRunes)
}

func (m Manager) initializeWithRetry(
	ctx context.Context,
	orgID, projectID, agentID uuid.UUID,
	conn executionstore.MCPConnectionRecord,
	server agentconfig.RuntimeMCPServer,
	canDefer bool,
) (executionstore.MCPConnectionRecord, error) {
	if conn.SessionDeferred {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, operationTimeout)
		defer cancel()
	}
	var cause error
	for attempt := 1; attempt <= InitializeMaxAttempts; attempt++ {
		ready, err := m.initialize(ctx, orgID, projectID, agentID, conn, server, canDefer)
		cause = err
		if cause == nil {
			return ready, nil
		}
		cause = ClarifyTransportError(cause, conn.EndpointURL)
		if attempt == InitializeMaxAttempts || !IsRetryableConnectionFailure(cause) {
			break
		}
		backoff := time.Second
		switch attempt {
		case 1:
			backoff = 250 * time.Millisecond
		case 2:
			backoff = 500 * time.Millisecond
		}
		if m.Backoff != nil {
			backoff = m.Backoff(attempt)
		}
		if err := sleepBackoff(ctx, backoff); err != nil {
			cause = errors.Join(cause, err)
			break
		}
	}
	return executionstore.MCPConnectionRecord{}, cause
}

func (m Manager) readyConnectionByID(
	ctx context.Context,
	projectID, agentID, id uuid.UUID,
) (executionstore.MCPConnectionRecord, error) {
	conn, found, err := m.Execution.GetMCPConnectionByID(ctx, projectID, agentID, id)
	if err != nil {
		return executionstore.MCPConnectionRecord{}, err
	}
	if !found || conn.State != executionstore.MCPConnectionStateReady {
		return executionstore.MCPConnectionRecord{}, fmt.Errorf("mcp connection %s is not ready after refresh", id)
	}
	return conn, nil
}

// ClarifyTransportError rewrites worker-side transport guard errors
// (SSRF block, redirect block) into operator-readable messages that point at
// the configuration that caused them. The original sentinel is preserved in
// the error chain so callers can still match it with errors.Is.
func ClarifyTransportError(cause error, endpointURL string) error {
	if cause == nil {
		return nil
	}
	if errors.Is(cause, ssrf.ErrBlockedAddress) {
		return fmt.Errorf(
			"mcp endpoint %s is blocked by the outbound network policy: %w",
			endpointURL,
			cause,
		)
	}
	if errors.Is(cause, outboundhttp.ErrRedirect) {
		return fmt.Errorf(
			"mcp endpoint %s issued an HTTP redirect; configure a stable endpoint URL "+
				"(redirects are blocked to avoid leaking the MCP session header): %w",
			endpointURL,
			cause,
		)
	}
	return cause
}

func (m Manager) initialize(
	ctx context.Context,
	orgID, projectID, agentID uuid.UUID,
	conn executionstore.MCPConnectionRecord,
	server agentconfig.RuntimeMCPServer,
	canDefer bool,
) (executionstore.MCPConnectionRecord, error) {
	wireConn, identity, err := m.Connection(ctx, orgID, projectID, conn, server, "", "")
	if err != nil {
		return executionstore.MCPConnectionRecord{}, err
	}
	catalog, _, err := m.Execution.GetMCPServerCatalog(ctx, identity)
	if err != nil {
		return executionstore.MCPConnectionRecord{}, internalFailure(err)
	}
	if catalogUsable(catalog, true) {
		return m.initializeStateless(
			ctx, projectID, agentID, conn, server, identity, catalog, m.statelessCatalogFetch(wireConn, nil),
		)
	}
	var legacyErr error
	if catalogUsable(catalog, false) && catalog.ToolsFreshAt(m.now()) {
		if canDefer {
			return m.bindCatalog(ctx, projectID, agentID, conn, server, "", "", catalog)
		}
		if conn.SessionDeferred {
			ready, err := m.initializeLegacy(ctx, projectID, agentID, conn, server, wireConn, identity)
			if err == nil || (!IndicatesLegacyServer(err) && !IsStatelessProtocolError(err)) {
				return ready, err
			}
			legacyErr = err
		}
	}
	probe, err := m.probeServer(ctx, wireConn)
	if err != nil {
		return executionstore.MCPConnectionRecord{}, fmt.Errorf("probe mcp server %q: %w", conn.ServerKey, err)
	}
	if probe.Stateless {
		return m.initializeStateless(
			ctx, projectID, agentID, conn, server, identity, catalog, m.statelessCatalogFetch(wireConn, &probe.Discover),
		)
	}
	if legacyErr != nil {
		return executionstore.MCPConnectionRecord{}, legacyErr
	}
	return m.initializeLegacy(ctx, projectID, agentID, conn, server, wireConn, identity)
}

func validateDiscoveredTools(server agentconfig.RuntimeMCPServer, tools []*sdkmcp.Tool) error {
	seen := make(map[string]struct{}, len(tools))
	for index, tool := range tools {
		if tool == nil {
			return fmt.Errorf("tool at index %d is null", index)
		}
		if _, enabled := server.ResolveTool(tool.Name); enabled {
			if err := toolcatalog.ValidateMCPRuntimeToolName(server.ServerKey, tool.Name); err != nil {
				return fmt.Errorf("tool name %q cannot be exposed to the model: %w", tool.Name, err)
			}
		}
		if _, duplicate := seen[tool.Name]; duplicate {
			return fmt.Errorf("duplicate tool name %q", tool.Name)
		}
		seen[tool.Name] = struct{}{}
	}
	return nil
}

func (m Manager) Connection(
	ctx context.Context,
	orgID, projectID uuid.UUID,
	conn executionstore.MCPConnectionRecord,
	server agentconfig.RuntimeMCPServer,
	sessionID, protocolVersion string,
) (Conn, executionstore.MCPServerCatalogIdentity, error) {
	if server.Auth != nil && server.ServerKey != "" && server.ServerKey != conn.ServerKey {
		return Conn{}, executionstore.MCPServerCatalogIdentity{}, fmt.Errorf(
			"mcp auth server key mismatch: connection %q config %q",
			conn.ServerKey,
			server.ServerKey,
		)
	}
	hash, err := executionstore.MCPServerConfigHash(server)
	if err != nil {
		return Conn{}, executionstore.MCPServerCatalogIdentity{}, err
	}
	if conn.ConfigHash != hash {
		return Conn{}, executionstore.MCPServerCatalogIdentity{}, fmt.Errorf(
			"%w: mcp server %q", ErrConnectionConfigChanged, conn.ServerKey)
	}
	return m.connection(ctx, orgID, projectID, conn.ServerKey, conn.EndpointURL, server.Auth, sessionID, protocolVersion)
}

func (m Manager) connection(
	ctx context.Context,
	orgID, projectID uuid.UUID,
	serverKey, endpointURL string,
	auth *agentconfig.RuntimeMCPAuth,
	sessionID, protocolVersion string,
) (Conn, executionstore.MCPServerCatalogIdentity, error) {
	wireConn := Conn{EndpointURL: endpointURL, MCPSessionID: sessionID, ProtocolVersion: protocolVersion}
	identity := executionstore.MCPServerCatalogIdentity{OrgID: orgID, EndpointURL: endpointURL}
	if auth == nil {
		return wireConn, identity, nil
	}
	secretID := auth.SecretID
	kind, err := mcpAuthSecretKind(auth.Type)
	if err != nil {
		return Conn{}, identity, fmt.Errorf("resolve mcp auth secret kind for %q: %w", serverKey, err)
	}
	secretPayload, err := m.Secrets.ReadProjectAvailableSecretPayload(
		ctx,
		secretstore.ReadProjectAvailableSecretPayloadInput{
			OrgID:     orgID,
			ProjectID: projectID,
			SecretID:  secretID,
			Kind:      kind,
		},
	)
	if err != nil {
		return Conn{}, identity, wrapStoreErr(fmt.Errorf("read mcp auth secret for %q: %w", serverKey, err))
	}
	payload := secretPayload.Payload
	credential := &executionstore.MCPServerCatalogCredential{
		SecretID:        secretID,
		SecretVersionID: secretPayload.CurrentVersionID,
	}
	identity.Credential = credential
	switch auth.Type {
	case agentconfig.MCPAuthTypeBearer:
		wireConn.BearerToken = payload[secrets.KeyValue]
	case agentconfig.MCPAuthTypeOAuth:
		token, versionID, err := m.oauthBearerToken(ctx, serverKey, endpointURL, orgID, projectID, secretID, secretPayload)
		if err != nil {
			return Conn{}, identity, err
		}
		wireConn.BearerToken = token
		credential.SecretVersionID = versionID
	case agentconfig.MCPAuthTypeSigV4:
		credential.AWSRegion = auth.Region
		credential.AWSService = auth.Service
		provider, err := sigv4.ResolveCredentialProvider(
			m.SigV4CredentialCache,
			secretID,
			secretPayload.CurrentVersionID,
			auth.Region,
			payload,
		)
		if err != nil {
			return Conn{}, identity, fmt.Errorf("%w: prepare SigV4 MCP auth for %q: %w", ErrCredential, serverKey, err)
		}
		signer, err := sigv4.NewSigner(auth.Service, auth.Region, provider)
		if err != nil {
			return Conn{}, identity, fmt.Errorf("%w: prepare SigV4 MCP auth for %q: %w", ErrCredential, serverKey, err)
		}
		wireConn.prepareRequest = signer.Sign
		return wireConn, identity, nil
	default:
		return Conn{}, identity, fmt.Errorf("unsupported mcp auth type %q", auth.Type)
	}
	if wireConn.BearerToken == "" {
		return Conn{}, identity, fmt.Errorf(
			"%w: mcp auth secret for %q is missing bearer token material",
			ErrCredential,
			serverKey,
		)
	}
	return wireConn, identity, nil
}

const oauthRefreshSkew = time.Minute

const (
	defaultOAuthRefreshLeaseTTL = 30 * time.Second
	defaultOAuthRefreshMaxWaits = 160
	defaultOAuthRefreshWait     = 250 * time.Millisecond
	maxDefaultOAuthRefreshWait  = time.Second
	oauthRefreshOwnerHeadroom   = 2 * time.Second
)

func (m Manager) oauthBearerToken(
	ctx context.Context,
	serverKey, endpointURL string,
	orgID, projectID, secretID uuid.UUID,
	secretPayload secretstore.SecretPayloadRecord,
) (string, uuid.UUID, error) {
	token, fresh, err := m.oauthAccessToken(serverKey, endpointURL, secretPayload)
	if err != nil {
		return "", uuid.Nil, err
	}
	if fresh {
		return token, secretPayload.CurrentVersionID, nil
	}
	return m.refreshOAuthBearerTokenWithLease(ctx, serverKey, endpointURL, orgID, projectID, secretID)
}

func (m Manager) refreshOAuthBearerTokenWithLease(
	ctx context.Context,
	serverKey, endpointURL string,
	orgID, projectID, secretID uuid.UUID,
) (string, uuid.UUID, error) {
	maxWaits := m.OAuthRefreshMaxWaits
	if maxWaits <= 0 {
		maxWaits = defaultOAuthRefreshMaxWaits
	}
	leaseTTL := m.OAuthRefreshLeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultOAuthRefreshLeaseTTL
	}
	for attempt := 0; ; attempt++ {
		leaseAttemptStarted := time.Now()
		lease, acquired, err := m.Secrets.AcquireProjectOAuthRefreshLease(
			ctx,
			secretstore.AcquireProjectOAuthRefreshLeaseInput{
				OrgID:     orgID,
				ProjectID: projectID,
				SecretID:  secretID,
				TTL:       leaseTTL,
			},
		)
		if err != nil {
			return "", uuid.Nil, internalFailure(fmt.Errorf("acquire mcp oauth refresh lease for %q: %w", serverKey, err))
		}
		if acquired {
			ownerTimeout := leaseTTL - time.Since(leaseAttemptStarted) - oauthRefreshOwnerHeadroom
			return m.refreshOAuthBearerTokenAsLeaseOwner(
				ctx,
				serverKey,
				endpointURL,
				projectID,
				lease,
				ownerTimeout,
			)
		}
		if attempt >= maxWaits {
			return "", uuid.Nil, fmt.Errorf("%w: mcp oauth refresh lease for %q is busy", ErrRefreshBusy, serverKey)
		}
		wait := min(defaultOAuthRefreshWait*time.Duration(attempt+1), maxDefaultOAuthRefreshWait)
		if m.OAuthRefreshWait != nil {
			wait = m.OAuthRefreshWait(attempt)
		}
		if err := sleepBackoff(ctx, wait); err != nil {
			return "", uuid.Nil, leaseWaitFailure(err, fmt.Sprintf("the mcp oauth refresh lease for %q", serverKey))
		}
		secretPayload, err := m.Secrets.ReadProjectAvailableSecretPayload(
			ctx,
			secretstore.ReadProjectAvailableSecretPayloadInput{
				OrgID:     orgID,
				ProjectID: projectID,
				SecretID:  secretID,
				Kind:      secrets.KindOAuthTokenSet,
			},
		)
		if err != nil {
			return "", uuid.Nil, wrapStoreErr(fmt.Errorf("read mcp auth secret for %q after refresh wait: %w", serverKey, err))
		}
		token, fresh, err := m.oauthAccessToken(serverKey, endpointURL, secretPayload)
		if err != nil {
			return "", uuid.Nil, err
		}
		if fresh {
			return token, secretPayload.CurrentVersionID, nil
		}
	}
}

func (m Manager) refreshOAuthBearerTokenAsLeaseOwner(
	callerCtx context.Context,
	serverKey, endpointURL string,
	projectID uuid.UUID,
	lease secretstore.OAuthRefreshLeaseRecord,
	timeout time.Duration,
) (string, uuid.UUID, error) {
	defer func() { _ = m.Secrets.ReleaseProjectOAuthRefreshLease(context.WithoutCancel(callerCtx), lease) }()
	if timeout <= 0 {
		return "", uuid.Nil, fmt.Errorf(
			"%w: mcp oauth refresh lease for %q has insufficient remaining time",
			ErrRefreshBusy,
			serverKey,
		)
	}
	if err := callerCtx.Err(); err != nil {
		return "", uuid.Nil, err
	}
	leaseOwnerCtx, cancel := context.WithTimeout(context.WithoutCancel(callerCtx), timeout)
	defer cancel()
	secretPayload, err := m.Secrets.ReadProjectAvailableSecretPayload(
		leaseOwnerCtx,
		secretstore.ReadProjectAvailableSecretPayloadInput{
			OrgID:     lease.OrgID,
			ProjectID: projectID,
			SecretID:  lease.SecretID,
			Kind:      secrets.KindOAuthTokenSet,
		},
	)
	if err != nil {
		return "", uuid.Nil, wrapStoreErr(fmt.Errorf("read mcp auth secret for %q as refresh lease owner: %w", serverKey, err))
	}
	payload := secretPayload.Payload
	token, fresh, err := m.oauthAccessToken(serverKey, endpointURL, secretPayload)
	if err != nil {
		return "", uuid.Nil, err
	}
	if fresh {
		return token, secretPayload.CurrentVersionID, nil
	}
	if secretPayload.CurrentVersionID != lease.ExpectedCurrentVersionID {
		return "", uuid.Nil, fmt.Errorf(
			"%w: mcp oauth refresh lease for %q no longer owns the current secret version",
			ErrRefreshBusy,
			serverKey,
		)
	}
	if payload[secrets.KeyRefreshToken] == "" {
		return "", uuid.Nil, fmt.Errorf(
			"%w: mcp oauth secret for %q is expired and has no refresh token",
			ErrCredential,
			serverKey,
		)
	}
	refreshed, err := RefreshOAuthToken(leaseOwnerCtx, OAuthRefreshInput{
		TokenEndpoint: payload[secrets.KeyTokenEndpoint],
		ClientID:      payload[secrets.KeyClientID],
		ClientSecret:  payload[secrets.KeyClientSecret],
		RefreshToken:  payload[secrets.KeyRefreshToken],
		Resource:      payload[secrets.KeyResource],
		HTTPClient:    m.OAuthHTTPClient,
	})
	if err != nil {
		return "", uuid.Nil, fmt.Errorf("%w: refresh mcp oauth token for %q: %w", ErrCredential, serverKey, err)
	}
	refreshedPayload := maps.Clone(payload)
	refreshedPayload[secrets.KeyAccessToken] = refreshed.AccessToken
	if refreshed.RefreshToken != "" {
		refreshedPayload[secrets.KeyRefreshToken] = refreshed.RefreshToken
	}
	if refreshed.IDToken != "" {
		refreshedPayload[secrets.KeyIDToken] = refreshed.IDToken
	}
	refreshedPayload[secrets.KeyTokenType] = refreshed.TokenType
	if len(refreshed.Scopes) > 0 {
		refreshedPayload[secrets.KeyScopes] = strings.Join(refreshed.Scopes, " ")
	}
	material, err := secrets.OAuthTokenSetMaterialFromPayload(
		refreshedPayload,
		refreshed.AccessTokenLifetime(),
	)
	if err != nil {
		return "", uuid.Nil, fmt.Errorf("%w: normalize refreshed mcp oauth token for %q: %w", ErrCredential, serverKey, err)
	}
	rotated, err := m.Secrets.RotateProjectAvailableOAuthSecret(
		leaseOwnerCtx,
		secretstore.RotateProjectAvailableOAuthSecretInput{
			ProjectID: projectID,
			Lease:     lease,
			Material:  material,
		},
	)
	if err != nil {
		if !errors.Is(err, storeerr.ErrConflict) {
			return "", uuid.Nil, internalFailure(fmt.Errorf("store refreshed mcp oauth token for %q: %w", serverKey, err))
		}
		current, readErr := m.Secrets.ReadProjectAvailableSecretPayload(
			leaseOwnerCtx,
			secretstore.ReadProjectAvailableSecretPayloadInput{
				OrgID:     lease.OrgID,
				ProjectID: projectID,
				SecretID:  lease.SecretID,
				Kind:      secrets.KindOAuthTokenSet,
			},
		)
		if readErr != nil {
			return "", uuid.Nil, wrapStoreErr(fmt.Errorf(
				"read mcp auth secret for %q after refresh conflict: %w",
				serverKey,
				readErr,
			))
		}
		currentToken, fresh, tokenErr := m.oauthAccessToken(serverKey, endpointURL, current)
		if tokenErr != nil {
			return "", uuid.Nil, tokenErr
		}
		if fresh {
			return currentToken, current.CurrentVersionID, nil
		}
		return "", uuid.Nil, fmt.Errorf(
			"%w: mcp oauth refresh lease for %q no longer owns the current secret version: %w",
			ErrRefreshBusy,
			serverKey,
			err,
		)
	}
	return refreshed.AccessToken, rotated.CurrentVersionID, nil
}

func (m Manager) oauthAccessToken(
	serverKey, endpointURL string,
	secretPayload secretstore.SecretPayloadRecord,
) (string, bool, error) {
	if mcpURL := secretPayload.Payload[secrets.KeyMCPURL]; mcpURL != "" && normalizedMCPURL(mcpURL) != endpointURL {
		return "", false, fmt.Errorf(
			"%w: mcp oauth secret for %q was authorized for a different mcp url",
			ErrCredential,
			serverKey,
		)
	}
	accessToken := secretPayload.Payload[secrets.KeyAccessToken]
	if accessToken == "" {
		return "", false, fmt.Errorf("%w: mcp oauth secret for %q is missing access token", ErrCredential, serverKey)
	}
	if !secretPayload.OAuthAccessTokenExpires || secretPayload.OAuthAccessTokenRemaining > oauthRefreshSkew {
		return accessToken, true, nil
	}
	return accessToken, false, nil
}

func normalizedMCPURL(raw string) string {
	if parsed, err := url.Parse(strings.TrimSpace(raw)); err == nil {
		return parsed.String()
	}
	return raw
}

func mcpAuthSecretKind(authType string) (secrets.Kind, error) {
	switch authType {
	case agentconfig.MCPAuthTypeBearer:
		return secrets.KindGeneric, nil
	case agentconfig.MCPAuthTypeOAuth:
		return secrets.KindOAuthTokenSet, nil
	case agentconfig.MCPAuthTypeSigV4:
		return secrets.KindAWSCredentials, nil
	default:
		return "", fmt.Errorf("unsupported mcp auth type %q", authType)
	}
}

func sleepBackoff(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func wrapStoreErr(err error) error {
	if storeerr.IsNotFound(err) || errors.Is(err, storeerr.ErrInvalidSecretRequest) {
		return err
	}
	return internalFailure(err)
}

// RecordedInitializationFailure returns a server's failed initialization as it was recorded on
// the connection, which Omnara shows wherever it shows the connection, and whether retrying soon
// may succeed. Errors that are not initialization failures, failures that could not be
// recorded, and failures of Omnara's own storage during initialization report false: they
// stay internal.
func RecordedInitializationFailure(err error) (message string, retryable bool, ok bool) {
	var initErr *InitializationError
	if !errors.As(err, &initErr) || !initErr.Recorded || initErr.Cause == nil {
		return "", false, false
	}
	message, retryable = InitializationDiagnostic(initErr.Cause)
	if message == "" {
		return "", false, false
	}
	return message, retryable, true
}
