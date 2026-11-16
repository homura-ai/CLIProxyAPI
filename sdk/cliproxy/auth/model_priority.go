package auth

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelconfig"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// MetadataModelPriority names per-model priority overrides in credential metadata.
const MetadataModelPriority = "model_priority"

// ParseModelPriority validates a model-pattern-to-integer object. Patterns are
// retained verbatim for persistence and deterministic lexical tie breaking.
func ParseModelPriority(value any) (map[string]int, error) {
	priorities := make(map[string]int)
	switch entries := value.(type) {
	case map[string]any:
		for pattern, raw := range entries {
			priority, errParse := parseModelPriorityInt(raw)
			if errParse != nil {
				return nil, fmt.Errorf("model_priority[%q]: %w", pattern, errParse)
			}
			priorities[pattern] = priority
		}
	case map[string]int:
		for pattern, priority := range entries {
			priorities[pattern] = priority
		}
	default:
		return nil, fmt.Errorf("model_priority must be an object mapping model patterns to integers")
	}
	for pattern := range priorities {
		if strings.TrimSpace(pattern) == "" {
			return nil, fmt.Errorf("model_priority patterns must not be empty")
		}
	}
	return priorities, nil
}

func parseModelPriorityInt(value any) (int, error) {
	switch number := value.(type) {
	case int:
		return number, nil
	case int64:
		if int64(int(number)) == number {
			return int(number), nil
		}
	case float64:
		// The positive bound is exclusive: float64(MaxInt) rounds up on 64-bit systems.
		limit := math.Ldexp(1, strconv.IntSize-1)
		if !math.IsNaN(number) && !math.IsInf(number, 0) && math.Trunc(number) == number && number >= -limit && number < limit {
			return int(number), nil
		}
	case json.Number:
		parsed, errParse := strconv.ParseInt(string(number), 10, strconv.IntSize)
		if errParse == nil {
			return int(parsed), nil
		}
	}
	return 0, fmt.Errorf("priority must be an integer in the platform int range")
}

// ValidateAuthModelPriority rejects invalid explicit overrides at credential
// load and mutation boundaries, following credential weight validation.
func ValidateAuthModelPriority(auth *Auth) error {
	if auth == nil {
		return nil
	}
	if raw, exists := auth.Metadata[MetadataModelPriority]; exists {
		_, errParse := ParseModelPriority(raw)
		return errParse
	}
	return nil
}

// authPriorityForModel uses exact matches first, then the longest matching
// wildcard. Equal lengths (including case variants) use lexical key order.
func authPriorityForModel(auth *Auth, model string) int {
	priority := authPriority(auth)
	if auth == nil || strings.TrimSpace(model) == "" {
		return priority
	}
	raw, exists := auth.Metadata[MetadataModelPriority]
	if !exists {
		return priority
	}
	priorities, errParse := ParseModelPriority(raw)
	if errParse != nil {
		return priority
	}
	model = canonicalModelLookupKey(model)
	bestPattern, bestKey := "", ""
	bestExact := false
	for key, candidatePriority := range priorities {
		pattern := strings.ToLower(strings.TrimSpace(key))
		exact := !strings.Contains(pattern, "*")
		if !modelconfig.MatchExcludedModelPattern(pattern, model) {
			continue
		}
		if bestKey == "" || (exact && !bestExact) || (exact == bestExact && (len(pattern) > len(bestPattern) || (len(pattern) == len(bestPattern) && key < bestKey))) {
			bestPattern, bestKey, bestExact = pattern, key, exact
			priority = candidatePriority
		}
	}
	return priority
}

type priorityModelResolverKey struct{}

// withPriorityModelResolver preserves per-auth model resolution even when the
// built-in selector receives an empty availability model for prevalidated auths.
func (m *Manager) withPriorityModelResolver(ctx context.Context, routeModel string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, priorityModelResolverKey{}, func(auth *Auth) string {
		return m.priorityModelForRequest(ctx, auth, routeModel)
	})
}

// priorityModelForAuth resolves the same upstream model identity as normal
// routing without advancing model-pool cursors during candidate comparison.
func (m *Manager) priorityModelForAuth(auth *Auth, routeModel string) string {
	resolved := m.selectionModelForAuth(auth, routeModel)
	if target := m.applyAPIKeyModelAlias(auth, resolved); strings.TrimSpace(target) != "" {
		return target
	}
	return resolved
}

type antigravityPriorityRequestKey struct{}

type antigravityPriorityRequest struct {
	payload        []byte
	executionModel string
}

func withAntigravityPriorityRequest(ctx context.Context, providers []string, req cliproxyexecutor.Request, executionModel string) context.Context {
	if !containsProvider(providers, "antigravity") {
		return ctx
	}
	return context.WithValue(ctx, antigravityPriorityRequestKey{}, antigravityPriorityRequest{req.Payload, executionModel})
}

type antigravityPriorityModelsKey struct{}

type antigravityPriorityModel struct {
	auth           *Auth
	resolved       string
	target         string
	deferAdmission bool
}

func (model antigravityPriorityModel) admissionBlock(auth *Auth, now time.Time, useCredits bool) (blockReason, time.Time) {
	if model.deferAdmission {
		return blockReasonNone, time.Time{}
	}
	// Selection already holds the live credential. Check it without recording an attempt.
	err := CheckAntigravityTargetModel(nil, auth, model.target, now, useCredits)
	if cooldown, ok := err.(*trustedRetryAfterError); ok {
		return blockReasonCooldown, cooldown.deadline
	}
	if err != nil {
		return blockReasonOther, time.Time{}
	}
	return blockReasonNone, time.Time{}
}

func antigravityPriorityModels(ctx context.Context) map[string]antigravityPriorityModel {
	if ctx == nil {
		return nil
	}
	models, _ := ctx.Value(antigravityPriorityModelsKey{}).(map[string]antigravityPriorityModel)
	return models
}

// Snapshot candidates under the manager lock, then read their catalogs without
// holding it. All selectors and scheduler plugins share the results for this pick.
func (m *Manager) withAntigravityPriorityModels(ctx context.Context, providers []string, routeModel string, opts cliproxyexecutor.Options) context.Context {
	if routeModel == "" || antigravityPriorityModels(ctx) != nil || !slices.ContainsFunc(providers, func(provider string) bool {
		return canonicalSchedulingProvider(provider) == "antigravity"
	}) {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	request, _ := ctx.Value(antigravityPriorityRequestKey{}).(antigravityPriorityRequest)
	source := opts.OriginalRequest
	if len(source) == 0 {
		source = request.payload
	}
	from := opts.SourceFormat.String()
	if from == "" {
		from = "antigravity"
	}
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	registryRef := registry.GetGlobalRegistry()
	m.mu.RLock()
	var candidates []*Auth
	hasOverrides := false
	for _, auth := range m.auths {
		if validAntigravityModelEnumAuth(auth) && eligibility.allows(auth, routeModel) && m.authSupportsRouteModel(registryRef, auth, routeModel) {
			_, candidateHasOverrides := auth.Metadata[MetadataModelPriority]
			hasOverrides = hasOverrides || candidateHasOverrides
			candidates = append(candidates, auth)
		}
	}
	if !hasOverrides {
		candidates = nil
	}
	for i, auth := range candidates {
		candidates[i] = auth.Clone()
	}
	m.mu.RUnlock()

	models := make(map[string]antigravityPriorityModel)
	cfg := m.runtimeConfigSnapshot()
	for _, auth := range candidates {
		resolved := m.priorityModelForAuth(auth, routeModel)
		upstream := resolved
		if request.executionModel != "" {
			upstream = request.executionModel
		}
		level := string(thinking.RequestedAntigravityThinkingLevel(source, from, upstream))
		base := thinking.ParseSuffix(upstream).ModelName
		// Catalog deprecation reroutes can change the model without a thinking level.
		selection := SelectAntigravityModel(ctx, auth, base, level, cfg)
		if selection.ID != base {
			models[auth.ID] = antigravityPriorityModel{
				auth: auth, resolved: resolved, target: selection.ID,
				// The executor will check the final target if an interceptor can change it.
				deferAdmission: opts.RequestAfterAuthInterceptor != nil,
			}
		}
	}
	return context.WithValue(ctx, antigravityPriorityModelsKey{}, models)
}

func (m *Manager) priorityModelForRequest(ctx context.Context, auth *Auth, routeModel string) string {
	resolved := m.priorityModelForAuth(auth, routeModel)
	if model := antigravityPriorityTarget(ctx, auth, resolved); model.target != "" {
		return model.target
	}
	return resolved
}

func antigravityPriorityTarget(ctx context.Context, auth *Auth, resolved string) antigravityPriorityModel {
	if auth != nil {
		if model, ok := antigravityPriorityModels(ctx)[auth.ID]; ok && model.resolved == resolved && SameAntigravityModelCatalogScope(model.auth, auth) {
			return model
		}
	}
	return antigravityPriorityModel{}
}

func authPriorityForRequest(ctx context.Context, auth *Auth, model string) int {
	if ctx != nil {
		if resolve, ok := ctx.Value(priorityModelResolverKey{}).(func(*Auth) string); ok {
			return authPriorityForModel(auth, resolve(auth))
		}
	}
	return authPriorityForModel(auth, rewriteModelForAuth(model, auth))
}
