package httpapi

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/omnara-ai/omnara/internal/textutil"
)

const (
	orgRoute       = "/orgs/{orgID}"
	projectRoute   = "/projects/{projectID}"
	agentRoute     = orgRoute + projectRoute + "/agents/{agentID}"
	creditsDocsURL = "https://docs.omnara.com/organization/costs#check-remaining-omnara-credits"
)

type routeHints []routeTemplate

type routeTemplate struct {
	path          string
	allow         string
	publicMethods []string
	parts         []string
	params        map[string]*regexp.Regexp
}

func newRouteHints(spec *openapi3.T) (routeHints, error) {
	var hints routeHints
	patterns := make(map[string]*regexp.Regexp)
	for _, path := range spec.Paths.InMatchingOrder() {
		item := spec.Paths.Value(path)
		route := routeTemplate{path: path, parts: strings.Split(path, "/"), params: make(map[string]*regexp.Regexp)}
		var methods []string
		for method, op := range item.Operations() {
			methods = append(methods, method)
			if op.Extensions["x-hidden"] != true {
				route.publicMethods = append(route.publicMethods, method)
			}
		}
		slices.Sort(methods)
		route.allow = strings.Join(methods, ", ")
		for _, ref := range item.Parameters {
			param := ref.Value
			if param.In != openapi3.ParameterInPath {
				continue
			}
			pattern := param.Schema.Value.Pattern
			if patterns[pattern] == nil {
				re, err := regexp.Compile(pattern)
				if err != nil {
					return nil, fmt.Errorf("compile path parameter %s on %s: %w", param.Name, path, err)
				}
				patterns[pattern] = re
			}
			route.params["{"+param.Name+"}"] = patterns[pattern]
		}
		hints = append(hints, route)
	}
	return hints, nil
}

func (h routeHints) match(path string, exact bool) *routeTemplate {
	parts := strings.Split(path, "/")
routes:
	for i := range h {
		route := &h[i]
		if len(parts) != len(route.parts) {
			continue
		}
		for j, want := range route.parts {
			got := parts[j]
			if pattern := route.params[want]; pattern != nil {
				if (!exact && got == want) || pattern.MatchString(got) {
					continue
				}
			} else if got == want || (!exact && strings.ReplaceAll(got, "_", "-") == strings.ReplaceAll(want, "_", "-")) {
				continue
			}
			continue routes
		}
		return route
	}
	return nil
}

func (h routeHints) notFound(method, requestPath string, wrongMethod bool) (detail, allow string) {
	path := strings.TrimPrefix(requestPath, openAPIBasePath)
	shown := textutil.TruncateRunes(path, 200)
	if shown != path {
		shown += "…"
	}
	if len(path) > 512 {
		return fmt.Sprintf("no route for %s %s", method, shown), ""
	}
	if wrongMethod {
		if route := h.match(path, true); route != nil {
			allow = route.allow
			detail = fmt.Sprintf("%s %s is not supported; this path supports %s", method, shown, allow)
		}
	}
	if allow == "" {
		detail = fmt.Sprintf("no route for %s %s", method, shown)
	}
	if hint := h.suggest(method, strings.TrimSuffix(path, "/")); hint != "" {
		detail += "; " + hint
	} else if allow == "" && !strings.HasPrefix(path, "/orgs/") {
		detail += "; most routes are under /orgs/{orgID}/"
	}
	return detail, allow
}

func (h routeHints) suggest(method, path string) string {
	if path == "" {
		return ""
	}
	if route := h.match(path, false); route != nil {
		if slices.Contains(route.publicMethods, method) {
			return "did you mean " + method + " " + route.path + "?"
		}
		if method == http.MethodGet && route.path == agentRoute+"/inputs" {
			return "for pending inputs use GET " + agentRoute + "/inputs/backlog"
		}
	}
	if hint := discoveryHint(method, path); hint != "" {
		return hint
	}
	var candidates []string
	if alias := routeAlias(method, path); alias != path {
		path = alias
		candidates = append(candidates, path)
	}
	if rest, ok := strings.CutPrefix(path, "/orgs/"); ok {
		if org, resource, found := strings.Cut(rest, "/"); found {
			candidates = append(candidates, "/orgs/"+org+projectRoute+"/"+resource)
		}
	} else {
		candidates = append(candidates, orgRoute+path, orgRoute+projectRoute+path)
	}
	var suggestions []string
	for _, candidate := range candidates {
		route := h.match(candidate, false)
		if route != nil && slices.Contains(route.publicMethods, method) {
			suggestions = append(suggestions, method+" "+route.path)
		}
	}
	if len(suggestions) == 0 {
		return ""
	}
	return "did you mean " + strings.Join(suggestions, " or ") + "?"
}

func routeAlias(method, path string) string {
	switch method + " " + path {
	case "GET /users/me", "GET /auth/me", "GET /auth/whoami", "GET /whoami", "GET /user":
		return "/me"
	case "GET /organizations", "GET /organization", "GET /org":
		return "/orgs"
	}
	i := strings.LastIndexByte(path, '/') + 1
	parent, leaf := path[:i], strings.ReplaceAll(path[i:], "_", "-")
	switch method + " " + leaf {
	case "GET providers", "GET model-providers", "GET provider-configs":
		return parent + "model-provider-configs"
	case "GET profiles":
		return parent + "agent-profiles"
	case "GET keys":
		return parent + "api-keys"
	case "GET budget":
		return parent + "budgets"
	case "GET project-roles":
		normalized := strings.ReplaceAll(parent, "_", "-")
		if strings.Contains(normalized, "/members/") || strings.Contains(normalized, "/api-keys/") {
			return parent + "projects"
		}
	case "GET messages", "GET conversation", "GET history", "GET transcript":
		return parent + "events"
	case "GET waiting":
		return parent + "backlog"
	case "POST messages", "POST message", "POST send-message", "POST input", "POST prompt", "POST send":
		return parent + "inputs"
	}
	return path
}

func discoveryHint(method, path string) string {
	if method == http.MethodPost {
		switch strings.TrimPrefix(path, "/v1") {
		case "/chat/completions", "/completions", "/messages", "/responses":
			return "Omnara has no OpenAI- or Anthropic-compatible model endpoint, and agents take work at POST " +
				agentRoute + "/inputs"
		}
	}
	if method != http.MethodGet {
		return ""
	}
	if rest, ok := strings.CutPrefix(path, "/orgs/"); ok {
		_, path, _ = strings.Cut(rest, "/")
		path = "/" + path
	}
	switch strings.TrimPrefix(path, "/saas") {
	case "/billing", "/credit", "/credits", "/balance", "/wallet":
		return "to check remaining Omnara credits on hosted Omnara, see " + creditsDocsURL
	}
	const grants = "for models available to a project use GET " + orgRoute + projectRoute + "/model-grants"
	const providers = "list providers with GET " + orgRoute + "/model-provider-configs"
	if rest, ok := strings.CutPrefix(path, "/projects/"); ok {
		_, resource, _ := strings.Cut(rest, "/")
		switch strings.ReplaceAll(resource, "_", "-") {
		case "machine-pools":
			return "for pools available to a project use GET " + orgRoute + projectRoute +
				"/machine-pool-grants; list organization pools with GET " + orgRoute + "/machine-pools"
		case "members":
			return "list organization members with GET " + orgRoute + "/members"
		case "api-keys":
			return "list organization API keys with GET " + orgRoute + "/api-keys"
		case "models":
			return grants
		case "providers", "model-providers", "provider-configs", "model-provider-configs":
			return providers + "; " + grants
		}
	}
	switch path {
	case "/models", "/model-catalog", "/model_catalog":
		return providers + "; append /{modelProviderConfigID}/model-catalog for available models or " +
			"/{modelProviderConfigID}/models for configured models; " + grants
	}
	return ""
}

type queryParameter struct {
	name  string
	keyed bool
}

func queryParameters(item *openapi3.PathItem, operation *openapi3.Operation) []queryParameter {
	var params []queryParameter
	for _, refs := range []openapi3.Parameters{item.Parameters, operation.Parameters} {
		for _, ref := range refs {
			if ref == nil || ref.Value == nil || ref.Value.In != openapi3.ParameterInQuery {
				continue
			}
			params = append(params, queryParameter{name: ref.Value.Name, keyed: ref.Value.Style == "deepObject"})
		}
	}
	return params
}

func (p queryParameter) accepts(key string) bool {
	if p.keyed {
		return strings.HasPrefix(key, p.name+"[") && strings.HasSuffix(key, "]")
	}
	return key == p.name
}

func (p queryParameter) display() string {
	if p.keyed {
		return p.name + "[...]"
	}
	return p.name
}

func unsupportedQuery(method, path, key string, accepted []queryParameter) string {
	shown := textutil.TruncateRunes(key, 64)
	name := ""
	if shown == key {
		name = snakeCase(key)
	} else {
		shown += "…"
	}
	message := "unsupported query parameter: " + shown
	if method == http.MethodGet && path == agentRoute+"/turns/{turnID}/events" && name == "after_sequence" {
		return message + "; use before_sequence for earlier events in this turn or GET " +
			agentRoute + "/events with after_sequence to page forward across all turns"
	}
	if suggestion := closestQueryParameter(name, accepted); suggestion != "" {
		return message + " (did you mean " + suggestion + "?)"
	}
	if len(accepted) == 0 {
		return message + "; this route takes no query parameters"
	}
	names := make([]string, 0, len(accepted))
	for _, param := range accepted {
		names = append(names, param.display())
	}
	slices.Sort(names)
	return message + "; this route accepts " + strings.Join(names, ", ")
}

func closestQueryParameter(name string, accepted []queryParameter) string {
	if name == "" {
		return ""
	}
	for _, param := range accepted {
		if name == param.name || name+"_id" == param.name {
			return param.display()
		}
	}
	var suggestion string
	for _, param := range accepted {
		if len(name) < 2 || len(param.name) < 2 || !oneEditApart(name, param.name) {
			continue
		}
		if suggestion != "" {
			return ""
		}
		suggestion = param.display()
	}
	return suggestion
}

func oneEditApart(a, b string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(b)-len(a) > 1 {
		return false
	}
	for len(a) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	if len(a) != len(b) {
		return a == b[1:]
	}
	return len(a) > 0 && (a[1:] == b[1:] ||
		(len(a) > 1 && a[0] == b[1] && a[1] == b[0] && a[2:] == b[2:]))
}

func snakeCase(name string) string {
	var normalized strings.Builder
	var previous rune
	for i, r := range name {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(previous) || unicode.IsDigit(previous)) {
				normalized.WriteByte('_')
			}
			previous, r = r, unicode.ToLower(r)
		} else {
			previous = r
		}
		if r == '-' {
			r = '_'
		}
		normalized.WriteRune(r)
	}
	return normalized.String()
}
