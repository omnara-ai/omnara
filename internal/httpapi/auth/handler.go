package auth

import (
	"context"
	"crypto/rsa"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/authn"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/internal/ratelimit"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
)

type Store interface {
	OIDCSigningKey(context.Context) (*rsa.PrivateKey, error)
	AuthenticateOAuthAccessToken(context.Context, string) (identitystore.OAuthAccessTokenAuthentication, error)
	RevokeBrowserSession(context.Context, string) error
	StartPasswordSignup(
		context.Context,
		identitystore.PasswordSignupStartInput,
	) (identitystore.PasswordSignupStartRecord, error)
	ActiveAuthTokenEmail(context.Context, string, string) (string, error)
	CompletePasswordSignup(
		context.Context,
		identitystore.CompletePasswordSignupInput,
	) (identitystore.CompletePasswordSignupRecord, error)
	AuthenticatePasswordAndCreateSession(
		context.Context,
		identitystore.PasswordLoginSessionInput,
	) (identitystore.UserRecord, error)
	StartPasswordReset(
		context.Context,
		identitystore.PasswordResetStartInput,
	) (identitystore.PasswordResetStartRecord, error)
	CompletePasswordReset(context.Context, identitystore.CompletePasswordResetInput) (identitystore.UserRecord, error)
	PrimaryVerifiedEmailForUser(context.Context, uuid.UUID) (identitystore.UserEmailRecord, bool, error)
	ChangePassword(context.Context, identitystore.ChangePasswordInput) (identitystore.UserRecord, error)
	ListEnabledAuthConnectorSummaries(context.Context) ([]identitystore.AuthConnectorSummaryRecord, error)
	GetEnabledAuthConnectorBySlug(context.Context, string) (identitystore.AuthConnectorRecord, error)
	ResolveAuthIdentityUserAndCreateSession(
		context.Context,
		identitystore.ResolveAuthIdentitySessionInput,
	) (identitystore.UserRecord, error)
	StartDeviceAuthFlow(
		context.Context,
		identitystore.StartDeviceAuthFlowInput,
	) (identitystore.DeviceAuthFlowStartRecord, error)
	PollDeviceAuthFlow(
		context.Context,
		identitystore.DeviceAuthFlowPollInput,
	) (identitystore.DeviceAuthFlowPollRecord, error)
	ApproveDeviceAuthFlow(context.Context, identitystore.ApproveDeviceAuthFlowInput) error
	DenyDeviceAuthFlow(context.Context, identitystore.DenyDeviceAuthFlowInput) error
	CreateOAuthAuthorizationCode(context.Context, identitystore.CreateOAuthAuthorizationCodeInput) (string, error)
	ExchangeOAuthAuthorizationCode(
		context.Context,
		identitystore.ExchangeOAuthAuthorizationCodeInput,
	) (identitystore.OAuthTokenSetRecord, error)
	RefreshOAuthAccessToken(
		context.Context,
		identitystore.RefreshOAuthAccessTokenInput,
	) (identitystore.OAuthTokenSetRecord, error)
	PendingDeviceAuthFlow(
		context.Context,
		identitystore.DeviceAuthFlowPendingInput,
	) (identitystore.DeviceAuthFlowPendingRecord, error)
}

type CompromiseRevoker interface {
	RevokeUserTokensForCompromiseWithPasswordIfPresent(context.Context, uuid.UUID, string) error
}

type EmailSender interface {
	SendInvite(context.Context, string, string) error
	SendEmailVerification(context.Context, string, string) error
	SendPasswordReset(context.Context, string, string) error
	SendAccountExists(context.Context, string, string) error
	SendPasswordChangedNotice(context.Context, string) error
}

type PrincipalFunc func(context.Context) (identitystore.PrincipalRecord, bool)

type Handler struct {
	log                      *slog.Logger
	store                    Store
	compromiseRevoker        CompromiseRevoker
	clientRateLimits         authn.ClientRateLimits
	limiter                  ratelimit.Limiter
	oauthStates              OAuthStateStore
	email                    EmailSender
	signupEnabled            bool
	resetEnabled             bool
	publicURL                string
	mcpResourceURLs          []string
	trustedProxyNets         []*net.IPNet
	principalFromContext     PrincipalFunc
	httpClient               *http.Client
	clientMetadataHTTPClient *http.Client
}

type Config struct {
	Log                      *slog.Logger
	Store                    Store
	CompromiseRevoker        CompromiseRevoker
	ClientRateLimits         authn.ClientRateLimits
	Limiter                  ratelimit.Limiter
	OAuthStates              OAuthStateStore
	Email                    EmailSender
	SignupEnabled            bool
	ResetEnabled             bool
	PublicURL                string
	MCPResourceURLs          []string
	TrustedProxyNets         []*net.IPNet
	PrincipalFromContext     PrincipalFunc
	HTTPClient               *http.Client
	ClientMetadataHTTPClient *http.Client
}

type RouteAccess string

const (
	RouteAccessPublicSameOrigin RouteAccess = "public-same-origin"
	RouteAccessPublicAuth       RouteAccess = "public-auth"
	RouteAccessBrowserSession   RouteAccess = "browser-session"
	RouteAccessOAuthState       RouteAccess = "oauth-state"
)

type RouteContract struct {
	Method  string
	Pattern string
	Access  RouteAccess
}

const defaultOutboundHTTPTimeout = 30 * time.Second

func (r RouteContract) RequiresAuth() bool {
	return r.Access == RouteAccessBrowserSession
}

var authRouteContracts = []RouteContract{
	{Method: http.MethodGet, Pattern: OIDCDiscoveryPath, Access: RouteAccessPublicAuth},
	{Method: http.MethodGet, Pattern: OIDCJWKSPath, Access: RouteAccessPublicAuth},
	{Method: http.MethodGet, Pattern: OIDCUserInfoPath, Access: RouteAccessPublicAuth},
	{Method: http.MethodPost, Pattern: OIDCUserInfoPath, Access: RouteAccessPublicAuth},
	{Method: http.MethodGet, Pattern: OAuthAuthorizationServerMetadataPath, Access: RouteAccessPublicAuth},
	{Method: http.MethodPost, Pattern: "/api/auth/signup", Access: RouteAccessPublicSameOrigin},
	{Method: http.MethodPost, Pattern: "/api/auth/login", Access: RouteAccessPublicSameOrigin},
	{Method: http.MethodPost, Pattern: "/api/auth/logout", Access: RouteAccessBrowserSession},
	{Method: http.MethodPost, Pattern: "/api/auth/email/verify/request", Access: RouteAccessPublicSameOrigin},
	{Method: http.MethodPost, Pattern: "/api/auth/email/verify", Access: RouteAccessPublicSameOrigin},
	{Method: http.MethodPost, Pattern: "/api/auth/password/reset/request", Access: RouteAccessPublicSameOrigin},
	{Method: http.MethodPost, Pattern: "/api/auth/password/reset", Access: RouteAccessPublicSameOrigin},
	{Method: http.MethodPost, Pattern: "/api/auth/password/change", Access: RouteAccessBrowserSession},
	{Method: http.MethodPost, Pattern: "/api/auth/security/revoke-all", Access: RouteAccessBrowserSession},
	{Method: http.MethodGet, Pattern: authConnectorsPath, Access: RouteAccessPublicAuth},
	{Method: http.MethodGet, Pattern: authConnectorLoginPathPattern, Access: RouteAccessOAuthState},
	{Method: http.MethodGet, Pattern: authConnectorCallbackPattern, Access: RouteAccessOAuthState},
	{Method: http.MethodPost, Pattern: OAuthDeviceAuthorizationPath, Access: RouteAccessPublicAuth},
	{Method: http.MethodPost, Pattern: OAuthTokenPath, Access: RouteAccessPublicAuth},
	{Method: http.MethodGet, Pattern: "/api/auth/device/pending", Access: RouteAccessBrowserSession},
	{Method: http.MethodPost, Pattern: "/api/auth/device/approve", Access: RouteAccessBrowserSession},
	{Method: http.MethodPost, Pattern: "/api/auth/device/deny", Access: RouteAccessBrowserSession},
	{Method: http.MethodGet, Pattern: OAuthAuthorizePendingPath, Access: RouteAccessBrowserSession},
	{Method: http.MethodPost, Pattern: OAuthAuthorizeApprovePath, Access: RouteAccessBrowserSession},
	{Method: http.MethodPost, Pattern: OAuthAuthorizeDenyPath, Access: RouteAccessBrowserSession},
}

func RouteContracts() []RouteContract {
	return append([]RouteContract(nil), authRouteContracts...)
}

func New(config Config) *Handler {
	return &Handler{
		log:                      config.Log,
		store:                    config.Store,
		compromiseRevoker:        config.CompromiseRevoker,
		clientRateLimits:         config.ClientRateLimits.WithDefaults(),
		limiter:                  config.Limiter,
		oauthStates:              config.OAuthStates,
		email:                    config.Email,
		signupEnabled:            config.SignupEnabled,
		resetEnabled:             config.ResetEnabled,
		publicURL:                config.PublicURL,
		mcpResourceURLs:          config.MCPResourceURLs,
		trustedProxyNets:         config.TrustedProxyNets,
		principalFromContext:     config.PrincipalFromContext,
		httpClient:               httpClientWithoutRedirects(config.HTTPClient),
		clientMetadataHTTPClient: clientMetadataHTTPClient(config.ClientMetadataHTTPClient),
	}
}

func clientMetadataHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		return outboundhttp.NewPublicClient(outboundhttp.PublicClientOptions{Timeout: defaultOutboundHTTPTimeout})
	}
	return outboundhttp.CloneWithoutRedirects(client)
}

func httpClientWithoutRedirects(client *http.Client) *http.Client {
	if client == nil {
		client = &http.Client{Timeout: defaultOutboundHTTPTimeout}
	}
	return outboundhttp.CloneWithoutRedirects(client)
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /.well-known/openid-configuration", h.authorizationServerMetadataRoute)
	mux.HandleFunc("GET /.well-known/jwks.json", h.oidcJWKSRoute)
	mux.HandleFunc("GET /api/auth/userinfo", h.oidcUserInfoRoute)
	mux.HandleFunc("POST /api/auth/userinfo", h.oidcUserInfoRoute)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", h.authorizationServerMetadataRoute)
	mux.HandleFunc("POST /api/auth/signup", h.passwordSignupRoute)
	mux.HandleFunc("POST /api/auth/login", h.passwordLoginRoute)
	mux.HandleFunc("POST /api/auth/logout", h.logoutRoute)
	mux.HandleFunc("POST /api/auth/email/verify/request", h.resendEmailVerificationRoute)
	mux.HandleFunc("POST /api/auth/email/verify", h.completeEmailVerificationRoute)
	mux.HandleFunc("POST /api/auth/password/reset/request", h.requestPasswordResetRoute)
	mux.HandleFunc("POST /api/auth/password/reset", h.completePasswordResetRoute)
	mux.HandleFunc("POST /api/auth/password/change", h.changePasswordRoute)
	mux.HandleFunc("POST /api/auth/security/revoke-all", h.revokeAllAuthTokensRoute)
	mux.HandleFunc("GET /api/auth/connectors", h.listConnectorsRoute)
	mux.HandleFunc("GET /api/auth/connectors/{connector}/login", h.connectorLoginRoute)
	mux.HandleFunc("GET /api/auth/connectors/{connector}/callback", h.connectorCallbackRoute)
	mux.HandleFunc("POST /api/auth/device/code", h.startDeviceAuthRoute)
	mux.HandleFunc("POST /api/auth/device/token", h.tokenRoute)
	mux.HandleFunc("GET /api/auth/device/pending", h.pendingDeviceAuthRoute)
	mux.HandleFunc("POST /api/auth/device/approve", h.approveDeviceAuthRoute)
	mux.HandleFunc("POST /api/auth/device/deny", h.denyDeviceAuthRoute)
	mux.HandleFunc("GET /api/auth/oauth/authorize/pending", h.pendingOAuthAuthorizeRoute)
	mux.HandleFunc("POST /api/auth/oauth/authorize/approve", h.approveOAuthAuthorizeRoute)
	mux.HandleFunc("POST /api/auth/oauth/authorize/deny", h.denyOAuthAuthorizeRoute)
}
