package geminiinteractions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
)

func normalizedModelSlug(slug string) string {
	slug = strings.TrimSpace(slug)
	return strings.TrimPrefix(slug, "models/")
}

func (c Client) endpoint() route.StaticEndpoint {
	return route.StaticEndpoint{
		BaseURL:        c.BaseURL,
		DefaultBaseURL: defaultBaseURL,
		Path:           strings.TrimSpace(c.EndpointPath),
	}
}

func (c Client) routeClient() route.Client {
	return route.Client{
		ProviderModelSlug: c.RequestedProviderModelSlug(),
		ModelCapabilities: c.ModelCapabilities,
		Endpoint:          c.endpoint(),
		Auth:              c.Auth,
		Credentials:       c.Credentials,
		Transport: route.HTTPTransport{
			Client:      c.HTTPClient,
			Method:      http.MethodPost,
			IdleTimeout: c.IdleTimeout,
		},
		Protocol: protocol{client: c},
	}
}

func (c Client) Prepare(ctx context.Context, input model.PrepareInput) (model.PreparedRequest, error) {
	if strings.TrimSpace(c.EndpointPath) == "" {
		return model.PreparedRequest{}, route.SetupError{Err: errors.New("model endpoint path is required")}
	}
	return c.routeClient().Prepare(ctx, input)
}

func (c Client) Respond(ctx context.Context, input model.Request) (model.Response, error) {
	if strings.TrimSpace(c.EndpointPath) == "" {
		return model.Response{}, route.SetupError{Err: errors.New("model endpoint path is required")}
	}
	run := &continuationRun{}
	client := c.routeClient()
	client.Protocol = protocol{client: c, run: run}
	var usedCredential route.Auth
	client.Credentials = make([]route.Auth, len(c.Credentials))
	for i, credential := range c.Credentials {
		client.Credentials[i] = recordingAuth{Auth: credential, used: &usedCredential}
	}
	originalBody := input.ProviderRequest
	for {
		run.current, run.final = nil, nil
		hop, err := client.RespondStream(ctx, input)
		if err != nil {
			if len(run.hops) == 0 {
				return hop, err
			}
			return run.failureEvidence(hop, err), run.retryableFailure(err)
		}
		if run.final != nil {
			out := *run.final
			out.ProviderRequestID = hop.ProviderRequestID
			return out, nil
		}
		input.ProviderRequest, err = withContinuationToken(originalBody, run.token)
		if err != nil {
			return run.failureEvidence(hop, err), route.SetupError{Err: err}
		}
		// A continuation token belongs to the credential that produced it.
		if usedCredential != nil {
			client.Auth = route.Chain{c.Auth, usedCredential}
			client.Credentials = nil
		}
	}
}

type recordingAuth struct {
	route.Auth
	used *route.Auth
}

func (a recordingAuth) Apply(req *http.Request) error {
	if err := a.Auth.Apply(req); err != nil {
		return err
	}
	*a.used = a.Auth
	return nil
}

// Each hop decodes up to 64K tokens and a model emits at most 1M, so a run needing more is not converging.
const maxContinuationHops = 16

// continuationRun accumulates the hops of one response that Google splits at its per-request decode limit.
// https://aistudio.google.com/docs/long-decode
type continuationRun struct {
	hops              []interactionResponse
	incompleteCallIDs map[string]bool
	token             string
	nextBlockIdx      int
	toolIndex         int

	current *interactionResponse
	final   *model.Response
}

func (r *continuationRun) advance(hop interactionResponse, incompleteCallIDs map[string]bool) error {
	token := hop.ContinuationToken
	switch {
	case strings.TrimSpace(token) == "":
		return errors.New("gemini interaction requires continuation but returned no continuation_token")
	case token == r.token:
		return errors.New("gemini interaction continuation made no progress")
	case len(r.hops) >= maxContinuationHops:
		return fmt.Errorf("gemini interaction exceeded %d continuation hops", maxContinuationHops)
	}
	r.token = token
	r.hops = append(r.hops, hop)
	r.addIncompleteCallIDs(incompleteCallIDs)
	return nil
}

func (r *continuationRun) addIncompleteCallIDs(ids map[string]bool) {
	if r.incompleteCallIDs == nil {
		r.incompleteCallIDs = make(map[string]bool, len(ids))
	}
	maps.Copy(r.incompleteCallIDs, ids)
}

// failureEvidence reports what the abandoned run was billed for, without any of its content.
func (r *continuationRun) failureEvidence(hop model.Response, err error) model.Response {
	hops := r.hops
	if r.current != nil {
		hops = append(slices.Clone(hops), *r.current)
	}
	out := interactionResponseEvidence(mergeInteractionHops(hops))
	out.ProviderRequestID = hop.ProviderRequestID
	hopUsageUnknown := (r.current == nil || r.current.Usage == nil) && model.IsAmbiguousProviderOutcome(err)
	out.Usage.Incomplete = out.Usage.Incomplete || hop.Usage.Incomplete || hopUsageUnknown
	return out
}

// retryableFailure lets the whole response be retried when the provider rejects a continuation request:
// it already accepted the same request without the token.
func (r *continuationRun) retryableFailure(err error) error {
	var providerErr model.ProviderError
	if r.current != nil || model.IsAmbiguousProviderOutcome(err) || !errors.As(err, &providerErr) ||
		providerErr.Kind != model.ErrorKindInvalidRequest || providerErr.Retryable != nil {
		return err
	}
	providerErr.Retryable = new(true)
	return providerErr
}

// finishInteraction either records a hop that needs continuation, reporting done as false, or parses the response
// merged from every hop.
func (p protocol) finishInteraction(
	ctx context.Context,
	resp route.Response,
	hop interactionResponse,
	incompleteCallIDs map[string]bool,
) (out model.Response, done bool, err error) {
	if p.run == nil {
		out, err = p.parseInteractionResponse(ctx, resp, hop, incompleteCallIDs)
		return out, true, err
	}
	if strings.EqualFold(strings.TrimSpace(hop.Status), "requires_continuation") {
		if err := p.run.advance(hop, incompleteCallIDs); err != nil {
			return interactionResponseEvidence(hop), false, p.invalidResponseError(resp, err)
		}
		return interactionResponseEvidence(hop), false, nil
	}
	p.run.addIncompleteCallIDs(incompleteCallIDs)
	merged := mergeInteractionHops(append(slices.Clone(p.run.hops), hop))
	out, err = p.parseInteractionResponse(ctx, resp, merged, p.run.incompleteCallIDs)
	if err == nil {
		p.run.final = &out
	}
	return out, true, err
}

// withHopUsage keeps per-request call records from counting earlier hops again.
func withHopUsage(out model.Response, hop interactionResponse) model.Response {
	out.Usage = usageFromInteraction(hop.Usage)
	return out
}

func mergeInteractionHops(hops []interactionResponse) interactionResponse {
	merged := hops[0]
	merged.Steps = slices.Clone(merged.Steps)
	for _, hop := range hops[1:] {
		merged.ID = firstNonEmpty(hop.ID, merged.ID)
		merged.Model = firstNonEmpty(hop.Model, merged.Model)
		merged.ServiceTier = firstNonEmpty(hop.ServiceTier, merged.ServiceTier)
		merged.Status = hop.Status
		merged.Errors = hop.Errors
		merged.Steps = append(merged.Steps, withoutLeadingUserInput(hop.Steps)...)
		merged.Usage = addInteractionUsage(merged.Usage, hop.Usage)
	}
	return merged
}

// withoutLeadingUserInput drops input that a continuation hop echoes back, as Google's SDKs do.
func withoutLeadingUserInput(steps []json.RawMessage) []json.RawMessage {
	for len(steps) > 0 {
		var step struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(steps[0], &step) != nil || step.Type != "user_input" {
			break
		}
		steps = steps[1:]
	}
	return steps
}

func addInteractionUsage(a, b *interactionUsage) *interactionUsage {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	add := func(x, y modelenvelope.ReportedCount) modelenvelope.ReportedCount {
		return modelenvelope.ReportedCount{Count: x.Count + y.Count, Reported: x.Reported || y.Reported}
	}
	return &interactionUsage{
		TotalInputTokens:       add(a.TotalInputTokens, b.TotalInputTokens),
		TotalCachedTokens:      add(a.TotalCachedTokens, b.TotalCachedTokens),
		TotalOutputTokens:      add(a.TotalOutputTokens, b.TotalOutputTokens),
		TotalThoughtTokens:     add(a.TotalThoughtTokens, b.TotalThoughtTokens),
		TotalToolUseTokens:     add(a.TotalToolUseTokens, b.TotalToolUseTokens),
		TotalTokens:            add(a.TotalTokens, b.TotalTokens),
		InputTokensByModality:  addModalityTokens(a.InputTokensByModality, b.InputTokensByModality),
		CachedTokensByModality: addModalityTokens(a.CachedTokensByModality, b.CachedTokensByModality),
	}
}

// addModalityTokens returns nil only when neither side reported a breakdown.
func addModalityTokens(a, b []modalityTokens) []modalityTokens {
	if a == nil {
		return b
	}
	out := slices.Clone(a)
	for _, tokens := range b {
		index := slices.IndexFunc(out, func(existing modalityTokens) bool {
			return strings.EqualFold(existing.Modality, tokens.Modality)
		})
		if index < 0 {
			out = append(out, tokens)
			continue
		}
		out[index].Tokens += tokens.Tokens
	}
	return out
}

func withContinuationToken(body json.RawMessage, token string) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("decode gemini interactions request for continuation: %w", err)
	}
	encoded, err := json.Marshal(token)
	if err != nil {
		return nil, fmt.Errorf("encode gemini interactions continuation token: %w", err)
	}
	fields["continuation_token"] = encoded
	return json.Marshal(fields)
}
