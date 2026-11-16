package auth

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const priorityFableModel = "claude-fable-5-2"
const priorityOtherModel = "claude-opus-5-5"

func modelPriorityAccounts() (*Auth, *Auth) {
	return &Auth{
			ID: "a", Provider: "claude", Status: StatusActive,
			Attributes: map[string]string{"priority": "0"},
			Metadata:   map[string]any{MetadataModelPriority: map[string]any{priorityFableModel: float64(10)}},
		}, &Auth{
			ID: "b", Provider: "claude", Status: StatusActive,
			Attributes: map[string]string{"priority": "5"},
			Metadata:   map[string]any{MetadataModelPriority: map[string]any{"*fable*": float64(-10)}},
		}
}

func TestModelPriorityMatching(t *testing.T) {
	for _, test := range []struct {
		name, model, rules string
		want               int
	}{
		{"absent", priorityFableModel, "", 7},
		{"empty object", priorityFableModel, `{}`, 7},
		{"unmatched", priorityOtherModel, `{"*fable*":10}`, 7},
		{"empty model keeps base", "", `{"*":10}`, 7},
		{"exact beats wildcard", priorityFableModel, `{"claude-fable-5-2":-5,"*fable*":90}`, -5},
		{"longest wildcard", priorityFableModel, `{"*":90,"claude-*":20,"*fable*":-10}`, 20},
		{"case and whitespace", "  CLAUDE-FABLE-5-2  ", `{" CLAUDE-FABLE-5-2 ":-5}`, -5},
		{"thinking suffix", priorityFableModel + "(high)", `{"claude-fable-5-2":10}`, 10},
		{"multiple stars", priorityFableModel, `{"cl*de*fable*5*2":10}`, 10},
		{"anchored prefix", priorityFableModel, `{"fable*":10}`, 7},
		{"anchored suffix", priorityFableModel, `{"*fable":10}`, 7},
		{"lexical wildcard tie", "ab", `{"a*":20,"*b":-10}`, -10},
		{"lexical exact tie", "ab", `{"ab":20,"AB":-10}`, -10},
	} {
		t.Run(test.name, func(t *testing.T) {
			auth := &Auth{Attributes: map[string]string{"priority": "7"}, Metadata: map[string]any{}}
			if test.rules != "" {
				auth.Metadata[MetadataModelPriority] = ojson.Parse(test.rules).Value()
			}
			for i := 0; i < 100; i++ {
				if got := authPriorityForModel(auth, test.model); got != test.want {
					t.Fatalf("priority = %d, want %d", got, test.want)
				}
			}
		})
	}
}

func TestValidateAuthModelPriority(t *testing.T) {
	for _, raw := range []string{`null`, `[]`, `10`, `"high"`, `{"":1}`, `{"  ":1}`, `{"*":null}`, `{"*":true}`, `{"*":"10"}`, `{"*":1.5}`, `{"*":9223372036854775808}`} {
		t.Run(raw, func(t *testing.T) {
			metadata := map[string]any{MetadataModelPriority: ojson.Parse(raw).Value()}
			auth := &Auth{ID: "invalid", Provider: "claude", Metadata: metadata}
			if err := ValidateAuthModelPriority(auth); err == nil {
				t.Fatal("invalid rules accepted")
			}
			manager := NewManager(nil, nil, nil)
			if _, err := manager.Register(context.Background(), auth); err == nil {
				t.Fatal("manager registered invalid rules")
			}
			valid := &Auth{ID: auth.ID, Provider: auth.Provider}
			if _, err := manager.Register(context.Background(), valid); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.Update(context.Background(), auth); err == nil {
				t.Fatal("manager updated to invalid rules")
			}
		})
	}
	for _, raw := range []any{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := ParseModelPriority(map[string]any{"*": raw}); err == nil {
			t.Fatalf("accepted non-finite value %v", raw)
		}
	}
	for _, raw := range []any{map[string]any{}, map[string]any{"*": -10, "model": float64(0)}, map[string]int{"*": 10}} {
		if _, err := ParseModelPriority(raw); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRegisterFileSnapshotIfAbsentRejectsInvalidModelPriority(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid.json")
	data := []byte(`{"type":"codex","model_priority":{"*":1.5}}`)
	if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	auth := &Auth{
		ID:         "invalid.json",
		Provider:   "codex",
		Status:     StatusActive,
		Attributes: map[string]string{AttributePath: path},
		Metadata:   map[string]any{MetadataModelPriority: ojson.ParseBytes(data).Get(MetadataModelPriority).Value()},
	}
	auth.BindFileSnapshot(path, data)

	manager := NewManager(nil, nil, nil)
	registered, exists, errRegister := manager.RegisterFileSnapshotIfAbsent(context.Background(), auth)
	if _, ok := manager.GetByID(auth.ID); ok {
		t.Fatal("snapshot with invalid model_priority was registered")
	}
	if registered != nil || exists || errRegister == nil {
		t.Fatalf("RegisterFileSnapshotIfAbsent(invalid model_priority) = (%+v, %v, %v), want (nil, false, error)", registered, exists, errRegister)
	}
}

func TestModelPrioritySelectors(t *testing.T) {
	for _, selector := range []Selector{&RoundRobinSelector{}, &FillFirstSelector{}, &WeightedRoundRobinSelector{}} {
		for _, model := range []string{priorityFableModel, priorityOtherModel} {
			for _, state := range []string{"ready", "cooldown", "disabled", "unavailable"} {
				t.Run(strconv.Itoa(int(selectorStrategy(selector)))+"/"+model+"/"+state, func(t *testing.T) {
					a, b := modelPriorityAccounts()
					top, fallback := a, b
					if model == priorityOtherModel {
						top, fallback = b, a
					}
					want := top.ID
					switch state {
					case "cooldown":
						top.ModelStates = map[string]*ModelState{model: {Unavailable: true, NextRetryAfter: time.Now().Add(time.Hour), Quota: QuotaState{Exceeded: true}}}
					case "disabled":
						top.Disabled = true
					case "unavailable":
						top.Unavailable = true
						top.NextRetryAfter = time.Now().Add(time.Hour)
					}
					if state != "ready" {
						want = fallback.ID
					}
					picked, err := selector.Pick(context.Background(), "claude", model, cliproxyexecutor.Options{}, []*Auth{a, b})
					if err != nil || picked == nil || picked.ID != want {
						t.Fatalf("pick = %v, error = %v, want %s", picked, err, want)
					}
				})
			}
		}
	}
}

const antigravityPriorityTestGroup = "gemini-3.8-flash"

func registerAntigravityPriorityTestAuth(t *testing.T, manager *Manager, auth *Auth) {
	t.Helper()
	const group = antigravityPriorityTestGroup
	const high, low = group + "-high", group + "-low"
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: high}, {ID: low}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	registered, errRegister := manager.Register(t.Context(), auth)
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	if auth.Provider == "antigravity" && !manager.StoreAntigravityModelCatalog(t.Context(), registered, map[string]string{high: "HIGH", low: "LOW"},
		map[string]map[string]int{group: {"high": 8192, "low": 1024}}, nil) {
		t.Fatal("failed to publish thinking groups")
	}
}

func TestModelPriorityAntigravityThinkingVariants(t *testing.T) {
	const high, low = antigravityPriorityTestGroup + "-high", antigravityPriorityTestGroup + "-low"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "antigravity"})
	for _, account := range []struct {
		id        string
		high, low int
	}{
		{"priority-antigravity-high", 10, -10},
		{"priority-antigravity-low", -10, 10},
	} {
		registerAntigravityPriorityTestAuth(t, manager, &Auth{
			ID: account.id, Provider: "antigravity", Status: StatusActive,
			Metadata: map[string]any{MetadataModelPriority: map[string]int{high: account.high, low: account.low}},
		})
	}

	for _, test := range []struct {
		name, model, body, want string
	}{
		{"body selects low", high, `{"reasoning_effort":"low"}`, "priority-antigravity-low"},
		{"suffix overrides body", high + "(high)", `{"reasoning_effort":"low"}`, "priority-antigravity-high"},
		{"unlisted level keeps requested variant", high, `{"reasoning_effort":"medium"}`, "priority-antigravity-high"},
		{"no explicit level keeps requested variant", high, `{}`, "priority-antigravity-high"},
	} {
		t.Run(test.name, func(t *testing.T) {
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: []byte(test.body)}
			got, _, _, errPick := manager.pickNextMixed(t.Context(), []string{"antigravity"}, test.model, opts, nil)
			if errPick != nil || got == nil || got.ID != test.want {
				t.Fatalf("mixed pick = %v, error = %v, want %s", got, errPick, test.want)
			}
			got, errSelect := manager.SelectAuth(t.Context(), "antigravity", test.model, opts)
			if errSelect != nil || got == nil || got.ID != test.want {
				t.Fatalf("select = %v, error = %v, want %s", got, errSelect, test.want)
			}
		})
	}
}

type modelPriorityRerouteExecutor struct{ *issue7658CreditsExecutor }

func (e modelPriorityRerouteExecutor) CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.Execute(ctx, auth, req, opts)
}

func TestModelPriorityAntigravityCatalogReroute(t *testing.T) {
	const original, replacement = "gemini-3.8-flash", "gemini-4-hydrogen-high"
	const preferred, fallback, globalPriority = "priority-antigravity-replacement", "priority-antigravity-original", "priority-antigravity-global"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetRetryConfig(0, 0, 1)
	markUpstream := false
	execute := func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
		target := SelectAntigravityModel(ctx, auth, req.Model, "", nil).ID
		if target != replacement {
			t.Errorf("execution model = %q, want %q", target, replacement)
		}
		if err := CheckAntigravityTargetModel(ctx, auth, target, time.Now(), false); err != nil {
			if markUpstream {
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
			}
			return cliproxyexecutor.Response{}, RejectAntigravityTarget(err)
		}
		return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
	}
	executor := modelPriorityRerouteExecutor{&issue7658CreditsExecutor{
		executeFn: execute,
		streamFn: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
			resp, err := execute(ctx, auth, req, opts)
			if err != nil {
				return nil, err
			}
			chunks := make(chan cliproxyexecutor.StreamChunk, 1)
			chunks <- cliproxyexecutor.StreamChunk{Payload: resp.Payload}
			close(chunks)
			return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
		},
	}}
	manager.RegisterExecutor(executor)
	for _, account := range []struct {
		id        string
		overrides map[string]int
	}{
		{fallback, map[string]int{original: 10, replacement: -10}},
		{preferred, map[string]int{original: -10, replacement: 10}},
		{globalPriority, nil},
	} {
		registry.GetGlobalRegistry().RegisterClient(account.id, "antigravity", []*registry.ModelInfo{{ID: original}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(account.id) })
		auth := &Auth{ID: account.id, Provider: "antigravity", Status: StatusActive}
		if account.overrides != nil {
			auth.Metadata = map[string]any{MetadataModelPriority: account.overrides}
		}
		credential, errRegister := manager.Register(t.Context(), auth)
		if errRegister != nil {
			t.Fatal(errRegister)
		}
		if !manager.StoreAntigravityModelCatalogWithDeprecations(t.Context(), credential,
			map[string]string{replacement: "MODEL_PLACEHOLDER_M650"}, nil, nil,
			map[string]string{original: replacement}, nil) {
			t.Fatal("failed to publish catalog reroute")
		}
	}
	req := cliproxyexecutor.Request{Model: original}
	providers := []string{"antigravity"}
	if got, err := manager.Execute(t.Context(), providers, req, cliproxyexecutor.Options{}); err != nil || string(got.Payload) != preferred {
		t.Fatalf("execute = %q, error = %v, want %q", got.Payload, err, preferred)
	}
	for _, id := range []string{preferred, globalPriority} {
		retryAfter := time.Hour
		manager.MarkResult(t.Context(), Result{
			AuthID: id, Provider: "antigravity", Model: replacement, RetryAfter: &retryAfter,
			Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"},
		})
	}
	if got, err := manager.Execute(t.Context(), providers, req, cliproxyexecutor.Options{}); err != nil || string(got.Payload) != fallback {
		t.Fatalf("execute with higher tiers cooling down = %q, error = %v, want %q", got.Payload, err, fallback)
	}
	if calls := executor.NormalCalls(); len(calls) != 2 || calls[0] != preferred || calls[1] != fallback {
		t.Fatalf("executor calls = %v, want [%s %s]", calls, preferred, fallback)
	}

	opts := cliproxyexecutor.Options{
		RequestAfterAuthInterceptor: func(context.Context, cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
			return cliproxyexecutor.RequestAfterAuthInterceptResponse{}
		},
	}
	for _, mode := range []string{"execute", "count", "stream"} {
		t.Run("with interceptor/"+mode, func(t *testing.T) {
			before := len(executor.NormalCalls())
			payload, err := invokeAfterAuthMode(manager, "antigravity", original, mode, opts)
			if err != nil || string(payload) != fallback {
				t.Fatalf("%s with higher tiers cooling down = %q, error = %v, want %q", mode, payload, err, fallback)
			}
			if calls := executor.NormalCalls()[before:]; !slices.Equal(calls, []string{preferred, globalPriority, fallback}) {
				t.Fatalf("%s executor calls = %v, want [%s %s %s]", mode, calls, preferred, globalPriority, fallback)
			}
		})
	}
	t.Run("upstream attempt still spends slot", func(t *testing.T) {
		markUpstream = true
		before := len(executor.NormalCalls())
		if _, err := manager.Execute(t.Context(), providers, req, opts); err == nil {
			t.Fatal("execute succeeded after the only credential slot was spent upstream")
		}
		if calls := executor.NormalCalls()[before:]; !slices.Equal(calls, []string{preferred}) {
			t.Fatalf("executor calls = %v, want [%s]", calls, preferred)
		}
	})
}

func TestModelPriorityAntigravityTies(t *testing.T) {
	const high, low = antigravityPriorityTestGroup + "-high", antigravityPriorityTestGroup + "-low"
	const first, second = "priority-antigravity-tie-a", "priority-antigravity-tie-b"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "antigravity"})
	for _, id := range []string{first, second} {
		registerAntigravityPriorityTestAuth(t, manager, &Auth{
			ID: id, Provider: "antigravity", Status: StatusActive,
			Metadata: map[string]any{MetadataModelPriority: map[string]int{high: 10, low: 20}},
		})
	}

	t.Run("round robin by route model", func(t *testing.T) {
		for _, want := range []string{first, second} {
			for _, route := range []string{high + "(low)", low + "(high)"} {
				got, _, _, errPick := manager.pickNextMixed(t.Context(), []string{"antigravity"}, route, cliproxyexecutor.Options{}, nil)
				if errPick != nil || got == nil || got.ID != want {
					t.Fatalf("round robin for %s got %v, error = %v, want %s", route, got, errPick, want)
				}
			}
		}
	})

	const other = "a-priority-claude-tie"
	manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
	registerAntigravityPriorityTestAuth(t, manager, &Auth{
		ID: other, Provider: "claude", Status: StatusActive, Attributes: map[string]string{"priority": "20"},
	})
	antigravityFirst := []string{"antigravity", "claude"}
	claudeFirst := []string{"claude", "antigravity"}
	for _, delegate := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed round robin/delegated=%t", delegate), func(t *testing.T) {
			manager.SetSelector(&RoundRobinSelector{})
			if delegate {
				manager.SetPluginScheduler(&fakePluginScheduler{
					handled: true,
					resp:    pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinRoundRobin},
				})
				t.Cleanup(func() { manager.SetPluginScheduler(nil) })
			}
			for _, test := range []struct {
				providers []string
				want      string
			}{
				{antigravityFirst, first},
				{claudeFirst, other},
				{antigravityFirst, second},
				{antigravityFirst, other},
			} {
				got, _, _, errPick := manager.pickNextMixed(t.Context(), test.providers, high+"(low)", cliproxyexecutor.Options{}, nil)
				if errPick != nil || got == nil || got.ID != test.want {
					t.Fatalf("round robin for %v got %v, error = %v, want %s", test.providers, got, errPick, test.want)
				}
			}
		})
	}

	t.Run("fill first by provider order", func(t *testing.T) {
		manager.SetSelector(&FillFirstSelector{})
		for _, test := range []struct {
			providers []string
			want      string
		}{
			{antigravityFirst, first},
			{claudeFirst, other},
		} {
			got, _, _, errPick := manager.pickNextMixed(t.Context(), test.providers, high+"(low)", cliproxyexecutor.Options{}, nil)
			if errPick != nil || got == nil || got.ID != test.want {
				t.Fatalf("fill first for %v got %v, error = %v, want %s", test.providers, got, errPick, test.want)
			}
		}
	})
}

func TestModelPriorityAntigravityInterleavedRotation(t *testing.T) {
	const high, low = antigravityPriorityTestGroup + "-high", antigravityPriorityTestGroup + "-low"
	const first, second, other = "priority-interleaved-a", "priority-interleaved-b", "a-priority-interleaved-claude"
	for _, delegate := range []bool{false, true} {
		t.Run(fmt.Sprintf("delegated=%t", delegate), func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			manager.RegisterExecutor(schedulerTestExecutor{provider: "antigravity"})
			manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
			for _, id := range []string{first, second} {
				registerAntigravityPriorityTestAuth(t, manager, &Auth{
					ID: id, Provider: "antigravity", Status: StatusActive,
					Metadata: map[string]any{MetadataModelPriority: map[string]int{high: 20, low: 20}},
				})
			}
			registerAntigravityPriorityTestAuth(t, manager, &Auth{
				ID: other, Provider: "claude", Status: StatusActive, Attributes: map[string]string{"priority": "20"},
			})
			if delegate {
				manager.SetPluginScheduler(&fakePluginScheduler{
					handled: true,
					resp:    pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinRoundRobin},
				})
			}
			for _, test := range []struct{ route, want string }{
				{high + "(low)", first}, {high, second}, {high, other},
				{high, first}, {high + "(low)", second}, {high + "(low)", other},
			} {
				got, _, _, errPick := manager.pickNextMixed(t.Context(), []string{"antigravity", "claude"}, test.route, cliproxyexecutor.Options{}, nil)
				if errPick != nil || got == nil || got.ID != test.want {
					t.Fatalf("round robin for %s got %v, error = %v, want %s", test.route, got, errPick, test.want)
				}
			}
		})
	}
}

func TestModelPriorityAntigravityRotationAfterPriorityUpdate(t *testing.T) {
	const high, low = antigravityPriorityTestGroup + "-high", antigravityPriorityTestGroup + "-low"
	a := &Auth{ID: "priority-update-a", Provider: "antigravity", Status: StatusActive,
		Metadata: map[string]any{MetadataModelPriority: map[string]int{high: 20, low: 20}}}
	b := &Auth{ID: "priority-update-b", Provider: "antigravity", Status: StatusActive,
		Metadata: map[string]any{MetadataModelPriority: map[string]int{high: 10, low: 20}}}
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "antigravity"})
	registerAntigravityPriorityTestAuth(t, manager, a)
	registerAntigravityPriorityTestAuth(t, manager, b)

	pick := func(want string) {
		t.Helper()
		got, _, _, errPick := manager.pickNextMixed(t.Context(), []string{"antigravity"}, high+"(low)", cliproxyexecutor.Options{}, nil)
		if errPick != nil || got == nil || got.ID != want {
			t.Fatalf("round robin got %v, error = %v, want %s", got, errPick, want)
		}
	}
	pick(a.ID)
	updated, found := manager.GetByID(a.ID)
	if !found {
		t.Fatal("credential A disappeared")
	}
	updated.Metadata[MetadataModelPriority] = map[string]int{high: 10, low: 20}
	if _, errUpdate := manager.Update(t.Context(), updated); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	pick(b.ID)
}

func registerPriorityModels(t *testing.T, auths ...*Auth) {
	t.Helper()
	for _, auth := range auths {
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: priorityFableModel}, {ID: priorityOtherModel}})
		id := auth.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
}

func TestModelPriorityScheduler(t *testing.T) {
	for _, selector := range []Selector{&RoundRobinSelector{}, &FillFirstSelector{}, &WeightedRoundRobinSelector{}} {
		t.Run(strconv.Itoa(int(selectorStrategy(selector))), func(t *testing.T) {
			a, b := modelPriorityAccounts()
			registerPriorityModels(t, a, b)
			scheduler := newSchedulerForTest(selector, a, b)
			pick := func(model, want string, tried map[string]struct{}) {
				t.Helper()
				for _, mixed := range []bool{false, true} {
					var auth *Auth
					var err error
					if mixed {
						auth, _, err = scheduler.pickMixed(context.Background(), []string{"claude"}, model, cliproxyexecutor.Options{}, tried)
					} else {
						auth, err = scheduler.pickSingle(context.Background(), "claude", model, cliproxyexecutor.Options{}, tried)
					}
					if err != nil || auth == nil || auth.ID != want {
						t.Fatalf("model=%s mixed=%t: auth=%v error=%v, want %s", model, mixed, auth, err, want)
					}
				}
			}
			pick(priorityFableModel, a.ID, nil)
			pick(priorityOtherModel, b.ID, nil)
			pick(priorityFableModel, b.ID, map[string]struct{}{a.ID: {}})
			pick(priorityOtherModel, a.ID, map[string]struct{}{b.ID: {}})
			a.ModelStates = map[string]*ModelState{priorityFableModel: {Unavailable: true, NextRetryAfter: time.Now().Add(time.Hour), Quota: QuotaState{Exceeded: true}}}
			scheduler.upsertAuthResult(a, []string{priorityFableModel}, false)
			pick(priorityFableModel, b.ID, nil)
			pick(priorityOtherModel, b.ID, nil)
			a.ModelStates = nil
			scheduler.upsertAuthResult(a, []string{priorityFableModel}, false)
			pick(priorityFableModel, a.ID, nil)
			// A result scoped to another model must invalidate existing priority buckets.
			a.Metadata[MetadataModelPriority] = map[string]any{priorityFableModel: -20}
			scheduler.upsertAuthResult(a, []string{priorityOtherModel}, false)
			pick(priorityFableModel, b.ID, nil)
			delete(a.Metadata, MetadataModelPriority)
			scheduler.upsertAuth(a)
			pick(priorityFableModel, a.ID, nil)
			pick(priorityOtherModel, b.ID, nil)
			b.Disabled = true
			scheduler.upsertAuth(b)
			pick(priorityOtherModel, a.ID, nil)
		})
	}
}

func TestModelPriorityManagerAliasAndAffinity(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, affinity := range []bool{false, true} {
		for _, alias := range []bool{false, true} {
			for _, weighted := range []bool{false, true} {
				t.Run(strconv.FormatBool(affinity)+"/alias="+strconv.FormatBool(alias)+"/weighted="+strconv.FormatBool(weighted), func(t *testing.T) {
					var selector Selector = &RoundRobinSelector{}
					if weighted {
						selector = &WeightedRoundRobinSelector{}
					}
					if affinity {
						sticky := NewSessionAffinitySelector(selector)
						t.Cleanup(sticky.Stop)
						selector = sticky
					}
					manager := NewManager(nil, selector, nil)
					manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
					a, b := modelPriorityAccounts()
					fableRoute, otherRoute := priorityFableModel, priorityOtherModel
					if alias {
						a.Prefix, b.Prefix = "team", "team"
						fableRoute, otherRoute = "team/fable-route", "team/other-route"
						manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"claude": {
							{Name: priorityFableModel, Alias: "fable-route"}, {Name: priorityOtherModel, Alias: "other-route"},
						}})
					}
					for _, auth := range []*Auth{a, b} {
						registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: fableRoute}, {ID: otherRoute}, {ID: priorityFableModel}, {ID: priorityOtherModel}})
						id := auth.ID
						t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
						if _, err := manager.Register(context.Background(), auth); err != nil {
							t.Fatal(err)
						}
					}
					pick := func(model, session, want string) {
						t.Helper()
						auth, err := manager.SelectAuth(context.Background(), "claude", model, cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {session}}})
						if err != nil || auth == nil || auth.ID != want {
							t.Fatalf("model=%s session=%s: auth=%v error=%v, want %s", model, session, auth, err, want)
						}
					}
					pick(fableRoute, "stable", a.ID)
					pick(otherRoute, "stable", b.ID)
					retry := time.Hour
					manager.MarkResult(context.Background(), Result{AuthID: a.ID, Provider: "claude", Model: priorityFableModel, RetryAfter: &retry, Error: &Error{HTTPStatus: 429, Message: "quota"}})
					pick(fableRoute, "stable", b.ID)
					pick(otherRoute, "stable", b.ID)
					expireSessionAffinityPriorityModelCooldown(t, manager, a.ID, priorityFableModel)
					want := a.ID
					if affinity {
						want = b.ID
					}
					pick(fableRoute, "stable", want)
					pick(fableRoute, "fresh", a.ID)
				})
			}
		}
	}
}

func TestModelPriorityPluginSchedulerCandidates(t *testing.T) {
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	a, b := modelPriorityAccounts()
	for _, test := range []struct {
		model string
		a, b  int
	}{{priorityFableModel, 10, -10}, {priorityOtherModel, 0, 5}} {
		candidates := schedulerAuthCandidates(manager.withPriorityModelResolver(t.Context(), test.model), []*Auth{a, b}, test.model)
		if len(candidates) != 2 || candidates[0].Priority != test.a || candidates[1].Priority != test.b {
			t.Fatalf("model=%s: candidates=%+v", test.model, candidates)
		}
	}
}

func TestModelPriorityPluginSchedulerPlan(t *testing.T) {
	a, b := modelPriorityAccounts()
	// c ties with a for the Fable model although their base priorities differ.
	c := b.Clone()
	c.ID = "c"
	c.Metadata = map[string]any{MetadataModelPriority: map[string]any{priorityFableModel: float64(10)}}
	check := func(t *testing.T, got []pluginapi.SchedulerAuthCandidate) {
		t.Helper()
		if len(got) != 2 || got[0].ID != a.ID || got[1].ID != c.ID || got[0].Priority != 10 || got[1].Priority != 10 {
			t.Fatalf("candidates=%+v, want a and c at priority 10", got)
		}
	}
	var got []pluginapi.SchedulerAuthCandidate
	plugin := &testBindingAdvisorScheduler{fullActive: true, fullPick: func(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
		got = req.Candidates
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: a.ID}, true, nil
	}}
	t.Run("host", func(t *testing.T) {
		if _, errPick := NewPluginSchedulerPlan(plugin).Pick(t.Context(), PluginSchedulerRequest{
			Provider: "claude", Model: priorityFableModel, Candidates: []*Auth{a, b, c},
		}); errPick != nil {
			t.Fatal(errPick)
		}
		check(t, got)
	})
	t.Run("manager", func(t *testing.T) {
		got = nil
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
		manager.SetPluginScheduler(plugin)
		registerPriorityModels(t, a, b, c)
		for _, auth := range []*Auth{a, b, c} {
			if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
				t.Fatal(errRegister)
			}
		}
		if _, errSelect := manager.SelectAuth(t.Context(), "claude", priorityFableModel, cliproxyexecutor.Options{}); errSelect != nil {
			t.Fatal(errSelect)
		}
		check(t, got)
	})
}

func TestModelPrioritySessionBindingPlugins(t *testing.T) {
	checkPriorities := func(t *testing.T, got []pluginapi.SchedulerAuthCandidate) {
		t.Helper()
		priorities := make(map[string]int)
		for _, candidate := range got {
			priorities[candidate.ID] = candidate.Priority
		}
		if len(priorities) != 2 || priorities["a"] != 10 || priorities["b"] != -10 {
			t.Fatalf("candidates=%+v, want a at 10 and b at -10", got)
		}
	}
	pick := func(t *testing.T, plugin PluginScheduler) {
		t.Helper()
		manager, _ := newRestoreTestManager(t, time.Hour, "", nil, time.Time{}, plugin)
		a, b := modelPriorityAccounts()
		registerPriorityModels(t, a, b)
		for _, auth := range []*Auth{a, b} {
			if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
				t.Fatal(errRegister)
			}
		}
		selected, errSelect := manager.SelectAuth(t.Context(), "claude", priorityFableModel, newExplicitSessionOpts("priority-session"))
		if errSelect != nil || selected == nil || selected.ID != a.ID {
			t.Fatalf("auth=%v error=%v, want %s", selected, errSelect, a.ID)
		}
	}
	t.Run("advisor", func(t *testing.T) {
		plugin := &testBindingAdvisorScheduler{advisorActive: true}
		pick(t, plugin)
		if len(plugin.advisorReqs) != 1 {
			t.Fatalf("advisor calls=%d, want 1", len(plugin.advisorReqs))
		}
		checkPriorities(t, plugin.advisorReqs[0].Candidates)
	})
	t.Run("restore miss falls back by model priority", func(t *testing.T) {
		var got []pluginapi.SchedulerAuthCandidate
		pick(t, &fakeAdvisorAndRestorerPlugin{
			store: newFakePersistedBindingStore(), restorerEnabled: true,
			lookupHook: func(_ context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, error) {
				got = req.Candidates
				return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
			},
		})
		checkPriorities(t, got)
	})
}

func TestModelPriorityCopilotPublishedRoutes(t *testing.T) {
	const route = "copilot/alpha"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "copilot"})
	for _, account := range []struct {
		id, publishedRoute, nativeModel, basePriority string
		modelPriority                                 int
	}{
		{"priority-copilot-a", route, "alpha", "0", 10},
		{"priority-copilot-b", route, "alpha", "5", -10},
		{"priority-copilot-exact-only", route + "(high)", "beta", "20", 20},
	} {
		registryRef := registry.GetGlobalRegistry()
		registryRef.RegisterClient(account.id, "copilot", []*registry.ModelInfo{{ID: account.publishedRoute, MetadataModelID: account.nativeModel}})
		t.Cleanup(func() { registryRef.UnregisterClient(account.id) })
		auth := &Auth{
			ID:         account.id,
			Provider:   "copilot",
			Status:     StatusActive,
			Attributes: map[string]string{"priority": account.basePriority},
			Metadata:   map[string]any{MetadataModelPriority: map[string]int{"copilot/" + account.nativeModel: account.modelPriority}},
		}
		if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	for _, delegate := range []string{"", pluginapi.SchedulerBuiltinRoundRobin, pluginapi.SchedulerBuiltinFillFirst} {
		t.Run("delegate="+delegate, func(t *testing.T) {
			if delegate != "" {
				manager.SetPluginScheduler(&fakePluginScheduler{
					acrossPriorities: true, handled: true,
					resp: pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: delegate},
				})
			}
			for _, request := range []struct{ model, want string }{
				{route, "priority-copilot-a"},
				{route + "(high)", "priority-copilot-exact-only"},
			} {
				picked, errPick := manager.SelectAuth(t.Context(), "copilot", request.model, cliproxyexecutor.Options{})
				if errPick != nil || picked == nil || picked.ID != request.want {
					t.Fatalf("model=%s: pick=%v err=%v, want %s", request.model, picked, errPick, request.want)
				}
			}
		})
	}
	for _, id := range []string{"priority-copilot-a", "priority-copilot-b"} {
		auth, ok := manager.GetByID(id)
		if !ok {
			t.Fatalf("missing credential %s", id)
		}
		delete(auth.Metadata, MetadataModelPriority)
		if _, errUpdate := manager.Update(t.Context(), auth); errUpdate != nil {
			t.Fatal(errUpdate)
		}
	}
	picked, errPick := manager.SelectAuth(t.Context(), "copilot", route, cliproxyexecutor.Options{})
	if errPick != nil || picked == nil || picked.ID != "priority-copilot-b" {
		t.Fatalf("only the exact route has an override: pick=%v err=%v, want priority-copilot-b", picked, errPick)
	}
}

func TestModelPriorityCopilotDecisions(t *testing.T) {
	const native, route = "gpt-6-luna-decisions", "priority-ticket-router"
	const preferred, fallback, ineligible = "decisions-preferred", "decisions-fallback", "decisions-ineligible"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "copilot"})
	registryRef := registry.GetGlobalRegistry()
	for _, account := range []struct {
		id, basePriority string
		modelPriority    int
		decisions        bool
	}{
		{preferred, "0", 10, true},
		{fallback, "5", -10, true},
		{ineligible, "20", 20, false},
	} {
		model := copilot.Model{ID: native}
		if account.decisions {
			model.Endpoints = []string{copilot.Decisions}
		}
		registryRef.RegisterClient(account.id, "copilot", []*registry.ModelInfo{{ID: route, SourceModelID: "copilot/" + native}})
		t.Cleanup(func() { registryRef.UnregisterClient(account.id) })
		auth := &Auth{
			ID:             account.id,
			Provider:       "copilot",
			Status:         StatusActive,
			Attributes:     map[string]string{"priority": account.basePriority},
			Metadata:       map[string]any{MetadataModelPriority: map[string]int{"copilot/" + native: account.modelPriority}},
			CopilotCatalog: copilot.NewCatalog([]copilot.Model{model}, time.Now()),
		}
		if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
	}

	for _, delegate := range []string{"", pluginapi.SchedulerBuiltinRoundRobin, pluginapi.SchedulerBuiltinFillFirst} {
		t.Run("delegate="+delegate, func(t *testing.T) {
			if delegate != "" {
				manager.SetPluginScheduler(&fakePluginScheduler{
					acrossPriorities: true, handled: true,
					resp: pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: delegate},
				})
			}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIDecisions}
			picked, _, errPick := manager.pickNext(t.Context(), "copilot", route, opts, nil)
			if errPick != nil || picked == nil || picked.ID != preferred {
				t.Fatalf("pick = %v, err = %v, want %s", picked, errPick, preferred)
			}
			picked, _, _, errPick = manager.pickNextMixed(t.Context(), []string{"copilot"}, route, opts, map[string]struct{}{preferred: {}})
			if errPick != nil || picked == nil || picked.ID != fallback {
				t.Fatalf("fallback = %v, err = %v, want %s", picked, errPick, fallback)
			}
		})
	}
}

func TestModelPriorityDevinPublishedRoutes(t *testing.T) {
	const native, alias = "devin/swe-2", "team/devin/alias"
	const exact, exactSource = "devin/swe-2(high)", "devin/swe-3"
	const preferred, fallback, exactOnly = "priority-devin-a", "priority-devin-b", "priority-devin-exact"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "devin"})
	reg := registry.GetGlobalRegistry()
	for _, account := range []struct {
		id, basePriority string
		models           []*registry.ModelInfo
		priorities       map[string]int
	}{
		{preferred, "0", []*registry.ModelInfo{{ID: native, SourceModelID: native}, {ID: alias, SourceModelID: native}}, map[string]int{native: 100}},
		{fallback, "90", []*registry.ModelInfo{{ID: native, SourceModelID: native}, {ID: alias, SourceModelID: native}}, nil},
		{exactOnly, "120", []*registry.ModelInfo{{ID: exact, SourceModelID: exactSource}}, map[string]int{exactSource: 200}},
	} {
		reg.RegisterClient(account.id, "devin", account.models)
		t.Cleanup(func() { reg.UnregisterClient(account.id) })
		auth := &Auth{ID: account.id, Provider: "devin", Attributes: map[string]string{"priority": account.basePriority}}
		if account.priorities != nil {
			auth.Metadata = map[string]any{MetadataModelPriority: account.priorities}
		}
		if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	for _, delegate := range []string{"", pluginapi.SchedulerBuiltinRoundRobin, pluginapi.SchedulerBuiltinFillFirst} {
		t.Run("delegate="+delegate, func(t *testing.T) {
			if delegate != "" {
				manager.SetPluginScheduler(&fakePluginScheduler{
					acrossPriorities: true, handled: true,
					resp: pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: delegate},
				})
			}
			for _, request := range []struct{ model, want string }{
				{native, preferred}, {alias + "(high)", preferred}, {exact, exactOnly},
			} {
				picked, errPick := manager.SelectAuth(t.Context(), "devin", request.model, cliproxyexecutor.Options{})
				if errPick != nil || picked == nil || picked.ID != request.want {
					t.Fatalf("model=%s: pick=%v err=%v, want %s", request.model, picked, errPick, request.want)
				}
			}
		})
	}
}

func TestModelPriorityDevinPublishedSourceOverlappingCredentialPrefix(t *testing.T) {
	const model, preferred, fallback = "devin/swe-2", "priority-devin-prefixed", "priority-devin-unprefixed"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "devin"})
	reg := registry.GetGlobalRegistry()
	for _, account := range []*Auth{
		{ID: preferred, Provider: "devin", Prefix: "devin", Metadata: map[string]any{MetadataModelPriority: map[string]int{model: 100}}},
		{ID: fallback, Provider: "devin", Attributes: map[string]string{"priority": "90"}},
	} {
		reg.RegisterClient(account.ID, account.Provider, []*registry.ModelInfo{{ID: model, SourceModelID: model}})
		t.Cleanup(func() { reg.UnregisterClient(account.ID) })
		if _, errRegister := manager.Register(t.Context(), account); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	for _, delegate := range []string{"", pluginapi.SchedulerBuiltinRoundRobin, pluginapi.SchedulerBuiltinFillFirst} {
		t.Run("delegate="+delegate, func(t *testing.T) {
			if delegate != "" {
				manager.SetPluginScheduler(&fakePluginScheduler{
					acrossPriorities: true, handled: true,
					resp: pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: delegate},
				})
			}
			picked, _, _, errPick := manager.pickNextMixed(t.Context(), []string{"devin"}, model, cliproxyexecutor.Options{}, nil)
			if errPick != nil || picked == nil || picked.ID != preferred {
				t.Fatalf("model=%s: pick=%v err=%v, want %s", model, picked, errPick, preferred)
			}
		})
	}
}

func TestModelPriorityDelegationAndContinuity(t *testing.T) {
	const model, route = "gpt-5-codex", "priority-public-route"
	const httpID, wsID, claudeID = "priority-codex-http", "priority-codex-ws", "priority-claude"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
		"codex":  {{Name: model, Alias: route}},
		"claude": {{Name: model, Alias: route}},
	})
	manager.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
	manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
	for _, account := range []struct {
		id, provider, basePriority, websocket string
		priority                              int
	}{
		{httpID, "codex", "0", "false", 20},
		{wsID, "codex", "5", "true", 10},
		{claudeID, "claude", "0", "false", 20},
	} {
		registerSchedulerModels(t, account.provider, route, account.id)
		auth := &Auth{
			ID:         account.id,
			Provider:   account.provider,
			Status:     StatusActive,
			Attributes: map[string]string{"priority": account.basePriority, "websockets": account.websocket},
			Metadata:   map[string]any{MetadataModelPriority: map[string]int{model: account.priority}},
		}
		if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	for _, delegate := range []string{pluginapi.SchedulerBuiltinRoundRobin, pluginapi.SchedulerBuiltinFillFirst} {
		t.Run(delegate, func(t *testing.T) {
			manager.SetPluginScheduler(&fakePluginScheduler{
				acrossPriorities: true, handled: true,
				resp: pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: delegate},
			})
			ws := cliproxyexecutor.WithDownstreamWebsocket(t.Context())
			for _, request := range []struct{ pinned, want string }{{"", wsID}, {httpID, httpID}} {
				opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: request.pinned}}
				picked, errPick := manager.SelectAuth(ws, "codex", route, opts)
				if errPick != nil || picked == nil || picked.ID != request.want {
					t.Fatalf("websocket pin=%q: pick=%v err=%v, want %s", request.pinned, picked, errPick, request.want)
				}
			}
			for _, providers := range [][]string{{"codex"}, {"codex", "no-executor"}} {
				picked, _, _, errPick := manager.pickNextMixed(ws, providers, route, cliproxyexecutor.Options{}, nil)
				if errPick != nil || picked == nil || picked.ID != wsID {
					t.Errorf("mixed providers=%v: pick=%v err=%v, want %s", providers, picked, errPick, wsID)
				}
			}
		})
	}
	for _, request := range []struct {
		providers []string
		want      string
	}{{[]string{"codex", "claude"}, httpID}, {[]string{"claude", "codex"}, claudeID}} {
		picked, _, _, errPick := manager.pickNextMixed(t.Context(), request.providers, route, cliproxyexecutor.Options{}, nil)
		if errPick != nil || picked == nil || picked.ID != request.want {
			t.Fatalf("fill-first providers=%v: pick=%v err=%v, want %s", request.providers, picked, errPick, request.want)
		}
	}
	candidates := manager.buildCodexContinuityCandidates(t.Context(), []string{"codex"}, route+"(high)", cliproxyexecutor.Options{}, 0, false, 0, time.Now())
	if len(candidates) != 2 || candidates[0].ID != httpID || candidates[0].Priority != 20 || candidates[1].ID != wsID || candidates[1].Priority != 10 {
		t.Fatalf("continuity candidates=%+v, want %s(20), %s(10)", candidates, httpID, wsID)
	}
}

func TestModelPriorityAPIKeyAliasPreservesWebsocketPreference(t *testing.T) {
	const target, route = "gpt-5-codex", "public-codex"
	const httpID, wsID = "priority-alias-http", "priority-alias-ws"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.SetConfig(&internalconfig.Config{CodexKey: []internalconfig.CodexKey{{
		APIKey: "key-http",
		Models: []internalconfig.CodexModel{{Name: target, Alias: route}},
	}}})
	manager.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
	for _, auth := range []*Auth{
		{ID: httpID, Provider: "codex", Attributes: map[string]string{"api_key": "key-http", "priority": "10"},
			Metadata: map[string]any{MetadataModelPriority: map[string]int{"unrelated-model": 20}}},
		{ID: wsID, Provider: "codex", Attributes: map[string]string{"priority": "5", "websockets": "true"}},
	} {
		registerSchedulerModels(t, "codex", route, auth.ID)
		if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	ws := cliproxyexecutor.WithDownstreamWebsocket(t.Context())
	for _, request := range []struct {
		name         string
		ctx          context.Context
		pinned, want string
		tried        map[string]struct{}
	}{
		{name: "websocket", ctx: ws, want: wsID},
		{name: "pinned", ctx: ws, pinned: httpID, want: httpID},
		{name: "websocket-exhausted", ctx: ws, tried: map[string]struct{}{wsID: {}}, want: httpID},
		{name: "http", ctx: t.Context(), want: httpID},
	} {
		t.Run(request.name, func(t *testing.T) {
			opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: request.pinned}}
			picked, _, errPick := manager.pickNext(request.ctx, "codex", route, opts, request.tried)
			if errPick != nil || picked == nil || picked.ID != request.want {
				t.Errorf("single provider: pick=%v err=%v, want %s", picked, errPick, request.want)
			}
			picked, _, _, errPick = manager.pickNextMixed(request.ctx, []string{"codex", "no-executor"}, route, opts, request.tried)
			if errPick != nil || picked == nil || picked.ID != request.want {
				t.Errorf("mixed with one eligible provider: pick=%v err=%v, want %s", picked, errPick, request.want)
			}
		})
	}
}

func TestModelPriorityAPIKeyAliasesPreserveMixedSelection(t *testing.T) {
	const (
		firstRoute  = "priority-public-codex-first"
		secondRoute = "priority-public-codex-second"
		firstModel  = "gpt-5-codex"
		secondModel = "gpt-5.1-codex"
		codexID     = "priority-alias-z-codex"
		claudeID    = "priority-alias-a-claude"
	)
	for _, test := range []struct {
		name     string
		selector Selector
		want     []string
	}{
		{"fill-first provider order", &FillFirstSelector{}, []string{codexID, codexID, codexID, codexID}},
		{"round-robin route rotation", &RoundRobinSelector{}, []string{codexID, codexID, claudeID, claudeID}},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := NewManager(nil, test.selector, nil)
			manager.SetConfig(&internalconfig.Config{CodexKey: []internalconfig.CodexKey{{
				APIKey: "key-codex",
				Models: []internalconfig.CodexModel{{Name: firstModel, Alias: firstRoute}, {Name: secondModel, Alias: secondRoute}},
			}}})
			reg := registry.GetGlobalRegistry()
			for _, auth := range []*Auth{
				{
					ID: codexID, Provider: "codex",
					Attributes: map[string]string{"api_key": "key-codex"},
					Metadata:   map[string]any{MetadataModelPriority: map[string]int{firstModel: 10, secondModel: 10}},
				},
				{ID: claudeID, Provider: "claude", Attributes: map[string]string{"priority": "10"}},
			} {
				manager.RegisterExecutor(schedulerTestExecutor{provider: auth.Provider})
				reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: firstRoute}, {ID: secondRoute}})
				t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
				if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
					t.Fatal(errRegister)
				}
			}
			providers := []string{"codex", "claude"}
			for i, route := range []string{firstRoute, secondRoute, firstRoute, secondRoute} {
				picked, _, _, errPick := manager.pickNextMixed(t.Context(), providers, route, cliproxyexecutor.Options{}, nil)
				if errPick != nil || picked == nil || picked.ID != test.want[i] {
					t.Errorf("pick %d of %q: got %v, error %v, want %s", i, route, picked, errPick, test.want[i])
				}
			}
		})
	}
}

func TestModelPriorityAPIKeyAliasSeparatesWebsocketRotation(t *testing.T) {
	const target, route = "gpt-5-codex", "priority-websocket-alias"
	const wsA, httpB, httpC, wsD = "rotation-a", "rotation-b", "rotation-c", "rotation-d"
	for _, entry := range []string{"single", "mixed", "plugin-delegate"} {
		t.Run(entry, func(t *testing.T) {
			manager := NewManager(nil, &RoundRobinSelector{}, nil)
			manager.SetConfig(&internalconfig.Config{CodexKey: []internalconfig.CodexKey{{
				APIKey: "key-codex",
				Models: []internalconfig.CodexModel{{Name: target, Alias: route}},
			}}})
			manager.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
			for _, id := range []string{wsA, httpB, httpC, wsD} {
				auth := &Auth{
					ID: id, Provider: "codex",
					Attributes: map[string]string{"api_key": "key-codex"},
					Metadata:   map[string]any{MetadataModelPriority: map[string]int{target: 10}},
				}
				if id == wsA || id == wsD {
					auth.Attributes["websockets"] = "true"
				}
				registerSchedulerModels(t, "codex", route, id)
				if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
					t.Fatal(errRegister)
				}
			}
			if entry == "plugin-delegate" {
				manager.SetPluginScheduler(&fakePluginScheduler{
					handled: true, resp: pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinRoundRobin},
				})
			}
			ws := cliproxyexecutor.WithDownstreamWebsocket(t.Context())
			triedWebsocket := map[string]struct{}{wsA: {}, wsD: {}}
			for i, request := range []struct {
				ctx   context.Context
				tried map[string]struct{}
				want  string
			}{
				{ws, nil, wsA},
				{t.Context(), triedWebsocket, httpB},
				{ws, nil, wsD},
				{t.Context(), triedWebsocket, httpC},
				{ws, triedWebsocket, httpB},
				{ws, nil, wsA},
				{t.Context(), triedWebsocket, httpC},
			} {
				var picked *Auth
				var errPick error
				if entry == "mixed" {
					picked, _, _, errPick = manager.pickNextMixed(request.ctx, []string{"codex", "no-executor"}, route, cliproxyexecutor.Options{}, request.tried)
				} else {
					picked, _, errPick = manager.pickNext(request.ctx, "codex", route, cliproxyexecutor.Options{}, request.tried)
				}
				if picked == nil || errPick != nil {
					t.Fatalf("pick %d: no credential, error %v", i, errPick)
				}
				if picked.ID != request.want {
					t.Errorf("pick %d: got %s, want %s", i, picked.ID, request.want)
				}
			}
		})
	}
}

func TestModelPriorityPluginDelegationPreservesMixedRotation(t *testing.T) {
	const route = "mixed-public-model"
	manager := NewManager(nil, &FillFirstSelector{}, nil)
	manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
		"claude": {{Name: priorityFableModel, Alias: route}},
	})
	manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
	manager.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
	for _, auth := range []*Auth{
		{ID: "claude-a", Provider: "claude", Metadata: map[string]any{MetadataModelPriority: map[string]int{priorityFableModel: 10}}},
		{ID: "claude-z", Provider: "claude", Attributes: map[string]string{"priority": "10"}},
		{ID: "codex-b", Provider: "codex", Attributes: map[string]string{"priority": "10"}},
	} {
		registerSchedulerModels(t, auth.Provider, route, auth.ID)
		if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	manager.SetPluginScheduler(&fakePluginScheduler{
		handled: true, resp: pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinRoundRobin},
	})

	claudeFirst := []string{"claude", "codex"}
	codexFirst := []string{"codex", "claude"}
	for _, request := range []struct {
		providers []string
		want      string
	}{
		{claudeFirst, "claude-a"},
		{codexFirst, "codex-b"},
		{claudeFirst, "claude-z"},
		{codexFirst, "claude-a"},
		{claudeFirst, "codex-b"},
		{codexFirst, "claude-z"},
	} {
		picked, _, _, errPick := manager.pickNextMixed(t.Context(), request.providers, route, cliproxyexecutor.Options{}, nil)
		if errPick != nil || picked == nil || picked.ID != request.want {
			t.Fatalf("providers=%v: pick=%v err=%v, want %s", request.providers, picked, errPick, request.want)
		}
	}
}

func TestModelPriorityAPIKeyAliasStripsPrefixOnce(t *testing.T) {
	const target, route = "tenant/claude-fable-5-2", "tenant/public-model"
	for _, sticky := range []bool{false, true} {
		t.Run(strconv.FormatBool(sticky), func(t *testing.T) {
			var selector Selector = &WeightedRoundRobinSelector{}
			if sticky {
				affinity := NewSessionAffinitySelector(selector)
				t.Cleanup(affinity.Stop)
				selector = affinity
			}
			manager := NewManager(nil, selector, nil)
			manager.SetConfig(&internalconfig.Config{ClaudeKey: []internalconfig.ClaudeKey{
				{APIKey: "key-a", Prefix: "tenant", Models: []internalconfig.ClaudeModel{{Name: target, Alias: "public-model"}}},
				{APIKey: "key-b", Prefix: "tenant", Models: []internalconfig.ClaudeModel{{Name: target, Alias: "public-model"}}},
			}})
			manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
			a, b := modelPriorityAccounts()
			for _, auth := range []*Auth{a, b} {
				auth.Prefix = "tenant"
				auth.Attributes["api_key"] = "key-" + auth.ID
				auth.Metadata[MetadataModelPriority] = map[string]any{target: 10}
				if auth == b {
					auth.Metadata[MetadataModelPriority] = map[string]any{target: -10}
				}
				registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: route}, {ID: target}})
				id := auth.ID
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
				if _, err := manager.Register(context.Background(), auth); err != nil {
					t.Fatal(err)
				}
			}
			auth, err := manager.SelectAuth(context.Background(), "claude", route, cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"prefix-once"}}})
			if err != nil || auth == nil || auth.ID != a.ID {
				t.Fatalf("auth=%v error=%v, want %s", auth, err, a.ID)
			}
		})
	}
}

func TestModelPriorityKeepsPrefixWhenCaseDoesNotMatch(t *testing.T) {
	const route = "Tenant/model"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
	prefixed := &Auth{
		ID: "prefixed", Provider: "claude", Prefix: "tenant",
		Metadata: map[string]any{MetadataModelPriority: map[string]int{"tenant/model": -20, "model": 20}},
	}
	fallback := &Auth{ID: "unprefixed", Provider: "claude"}
	for _, auth := range []*Auth{prefixed, fallback} {
		registerSchedulerModels(t, "claude", route, auth.ID)
		if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	picked, _, errPick := manager.pickNext(t.Context(), "claude", route, cliproxyexecutor.Options{}, nil)
	if errPick != nil || picked == nil || picked.ID != fallback.ID {
		t.Fatalf("pick=%v err=%v, want %s", picked, errPick, fallback.ID)
	}
}

func TestModelPriorityExactAccountConfiguration(t *testing.T) {
	a, b := modelPriorityAccounts()
	b.Metadata[MetadataModelPriority] = map[string]any{priorityFableModel: -10}
	for _, model := range []string{priorityFableModel, priorityOtherModel, "claude-fable-5-1", "claude-sonnet-5-5"} {
		want := b.ID
		if model == priorityFableModel {
			want = a.ID
		}
		auth, err := (&FillFirstSelector{}).Pick(context.Background(), "claude", model, cliproxyexecutor.Options{}, []*Auth{a, b})
		if err != nil || auth == nil || auth.ID != want {
			t.Fatalf("model=%s auth=%v error=%v, want %s", model, auth, err, want)
		}
	}
}

func TestModelPriorityWeightedPoolSharesSchedulerAccounting(t *testing.T) {
	for _, size := range []int{3, maxExactWeightedPoolMembers + 2} {
		for _, prevalidated := range []bool{false, true} {
			t.Run(fmt.Sprintf("size=%d/prevalidated=%t", size, prevalidated), func(t *testing.T) {
				weighted := &WeightedRoundRobinSelector{}
				auths := make([]*Auth, size)
				for i := range auths {
					auths[i] = &Auth{
						ID: fmt.Sprintf("priority-pool-%04d", i), Provider: "claude",
						Attributes: map[string]string{"priority": strconv.Itoa(i % 2)},
						Metadata:   map[string]any{MetadataModelPriority: map[string]int{priorityFableModel: 100}},
					}
				}
				registerPriorityModels(t, auths...)
				scheduler := newSchedulerForTest(weighted, auths...)
				ctx, model := t.Context(), priorityFableModel
				if prevalidated {
					manager := NewManager(nil, weighted, nil)
					manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"claude": {{Name: priorityFableModel, Alias: "public-model"}}})
					ctx = manager.selectorContextForAvailableAuths(ctx, weighted, "public-model")
					ctx = withWeightedSelectorStateModel(ctx, weighted, priorityFableModel)
					model = ""
				}
				first, err := weighted.Pick(ctx, "claude", model, cliproxyexecutor.Options{}, auths)
				if err != nil || first == nil || first.ID != auths[0].ID {
					t.Fatalf("first pick=%v err=%v, want %s", first, err, auths[0].ID)
				}
				second, err := scheduler.pickSingle(t.Context(), "claude", priorityFableModel, cliproxyexecutor.Options{}, nil)
				if err != nil || second == nil || second.ID != auths[1].ID {
					t.Fatalf("scheduler pick=%v err=%v, want %s", second, err, auths[1].ID)
				}
				remaining := auths
				if size > maxExactWeightedPoolMembers {
					// Large pools share a dynamic ledger across retry subsets.
					// Small exact pools key their ledgers by candidate membership.
					remaining = auths[1:]
				}
				third, err := weighted.Pick(ctx, "claude", model, cliproxyexecutor.Options{}, remaining)
				if err != nil || third == nil || third.ID != auths[2].ID {
					t.Fatalf("retry pick=%v err=%v, want %s", third, err, auths[2].ID)
				}
			})
		}
	}
}

func TestModelPrioritySchedulerRebuildPreservesRotation(t *testing.T) {
	a, b := modelPriorityAccounts()
	b.Metadata[MetadataModelPriority] = map[string]int{priorityFableModel: 10}
	registerPriorityModels(t, a, b)
	scheduler := newSchedulerForTest(&RoundRobinSelector{}, a, b)
	pick := func(want string) {
		t.Helper()
		auth, err := scheduler.pickSingle(t.Context(), "claude", priorityFableModel, cliproxyexecutor.Options{}, nil)
		if err != nil || auth == nil || auth.ID != want {
			t.Fatalf("pick=%v err=%v, want %s", auth, err, want)
		}
	}
	pick(a.ID)
	scheduler.rebuild([]*Auth{a, b})
	pick(b.ID)
	scheduler.rebuild([]*Auth{a, b})
	pick(a.ID)
	b.Metadata[MetadataModelPriority] = map[string]int{priorityFableModel: 20}
	scheduler.rebuild([]*Auth{a, b})
	pick(b.ID)
}

func TestModelPriorityPluginExclusionsAndDelegation(t *testing.T) {
	for _, delegate := range []string{"", pluginapi.SchedulerBuiltinRoundRobin, pluginapi.SchedulerBuiltinFillFirst} {
		for _, mixed := range []bool{false, true} {
			for _, alias := range []bool{false, true} {
				t.Run(fmt.Sprintf("delegate=%s/mixed=%t/alias=%t", delegate, mixed, alias), func(t *testing.T) {
					sticky := NewSessionAffinitySelector(&RoundRobinSelector{})
					t.Cleanup(sticky.Stop)
					manager := NewManager(nil, sticky, nil)
					manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
					a, b := modelPriorityAccounts()
					c := a.Clone()
					c.ID = "c"
					c.Metadata[MetadataModelPriority] = map[string]int{priorityFableModel: -20}
					route := priorityFableModel
					if alias {
						route = "public-model"
						manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"claude": {{Name: priorityFableModel, Alias: route}}})
					}
					for _, auth := range []*Auth{a, b, c} {
						registerSchedulerModels(t, "claude", route, auth.ID)
						if _, err := manager.Register(t.Context(), auth); err != nil {
							t.Fatal(err)
						}
					}
					plugin := &fakePluginScheduler{acrossPriorities: true, handled: delegate != "", resp: pluginapi.SchedulerPickResponse{Handled: delegate != "", DelegateBuiltin: delegate}}
					manager.SetPluginScheduler(plugin)
					for _, excluded := range [][]string{nil, {a.ID}, {a.ID, b.ID}} {
						plugin.resp.ExcludeCandidates = excluded
						opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"plugin-priority"}}}
						var picked *Auth
						var err error
						if mixed {
							picked, _, _, err = manager.pickNextMixed(t.Context(), []string{"claude"}, route, opts, nil)
						} else {
							picked, _, err = manager.pickNext(t.Context(), "claude", route, opts, nil)
						}
						want := []*Auth{a, b, c}[len(excluded)].ID
						if err != nil || picked == nil || picked.ID != want {
							t.Fatalf("excluded=%v pick=%v err=%v, want %s", excluded, picked, err, want)
						}
					}
				})
			}
		}
	}
}

func TestModelPriorityPluginDelegationRefreshesCandidates(t *testing.T) {
	const route = "public-model"
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
	manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
		"claude": {{Name: priorityFableModel, Alias: route}},
	})
	preferred, excluded := modelPriorityAccounts()
	fallback := &Auth{
		ID: "fallback", Provider: "claude",
		Metadata: map[string]any{MetadataModelPriority: map[string]int{priorityFableModel: 0}},
	}
	for _, auth := range []*Auth{preferred, excluded, fallback} {
		registerSchedulerModels(t, "claude", route, auth.ID)
		if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	manager.SetPluginScheduler(&fakePluginScheduler{
		pick: func(ctx context.Context, _ pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
			manager.Remove(ctx, preferred.ID)
			return pluginapi.SchedulerPickResponse{
				Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinFillFirst,
				ExcludeCandidates: []string{excluded.ID},
			}, true, nil
		},
	})
	picked, errPick := manager.SelectAuth(t.Context(), "claude", route, cliproxyexecutor.Options{})
	if errPick != nil || picked == nil || picked.ID != fallback.ID {
		t.Fatalf("pick=%v err=%v, want %s", picked, errPick, fallback.ID)
	}
}
