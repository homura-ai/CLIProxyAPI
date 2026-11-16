package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAuthFileModelPriorityFields(t *testing.T) {
	auth := &coreauth.Auth{ID: "model-priority.json", Attributes: map[string]string{coreauth.AttributeSourceBackend: coreauth.AuthSourceFile, "path": t.TempDir() + "/model-priority.json"}}
	patch := func(raw string) error {
		fields, err := sdkAuth.ParseCredentialFieldPatch(map[string]json.RawMessage{coreauth.MetadataModelPriority: json.RawMessage(raw)})
		if err != nil {
			return err
		}
		fields.Apply(auth)
		return nil
	}
	if err := patch(`{"claude-fable-5-2":10,"*fable*":-10}`); err != nil {
		t.Fatal(err)
	}
	rules, err := coreauth.ParseModelPriority(auth.Metadata[coreauth.MetadataModelPriority])
	if err != nil || rules["claude-fable-5-2"] != 10 || rules["*fable*"] != -10 {
		t.Fatalf("rules=%v error=%v", rules, err)
	}
	h := &Handler{}
	entry := h.buildAuthFileEntry(auth, authFileQuotaContext{v8: true})
	if !reflect.DeepEqual(entry[coreauth.MetadataModelPriority], rules) {
		t.Fatalf("listing rules = %#v, want %#v", entry[coreauth.MetadataModelPriority], rules)
	}
	if err := patch(`null`); err != nil {
		t.Fatal(err)
	}
	if _, exists := auth.Metadata[coreauth.MetadataModelPriority]; exists {
		t.Fatal("null patch kept overrides")
	}
	if _, exists := auth.Attributes[coreauth.AttributeFileModelPriority]; exists {
		t.Fatal("null patch kept file marker")
	}
	for _, raw := range []string{`[]`, `"bad"`, `{"*":1.5}`, `{"*":"10"}`, `{"":10}`} {
		if err := patch(raw); err == nil {
			t.Fatalf("patch %s accepted invalid rules", raw)
		}
	}
	if _, err := sdkAuth.ParseCredentialFieldPatch(map[string]json.RawMessage{"model_priority.child": json.RawMessage(`10`)}); err == nil {
		t.Fatal("nested patch accepted")
	}
}

func TestAuthFilesListFromDisk_ReportsModelPriorityWithClaudePlanMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	authDir := t.TempDir()
	data := []byte(`{"type":"claude","organization_type":"claude_max","rate_limit_tier":"default_claude_max_20x","model_priority":{"claude-fable-5-2":-10}}`)
	if errWrite := os.WriteFile(filepath.Join(authDir, "claude.json"), data, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, nil)
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Set(ConfigV8ContextKey, true)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/credentials", nil)
	h.ListAuthFiles(ctx)
	if rec.Code != http.StatusOK {
		t.Fatalf("listing returned HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var response struct {
		Files []struct {
			OrganizationType string         `json:"organization_type"`
			RateLimitTier    string         `json:"rate_limit_tier"`
			ModelPriority    map[string]int `json:"model_priority"`
		} `json:"files"`
	}
	if errDecode := json.Unmarshal(rec.Body.Bytes(), &response); errDecode != nil {
		t.Fatal(errDecode)
	}
	if len(response.Files) != 1 {
		t.Fatalf("listing returned %d files, want 1", len(response.Files))
	}
	file := response.Files[0]
	if file.OrganizationType != "claude_max" || file.RateLimitTier != "default_claude_max_20x" || file.ModelPriority["claude-fable-5-2"] != -10 {
		t.Fatalf("listing lost credential metadata: %s", rec.Body.String())
	}
}
