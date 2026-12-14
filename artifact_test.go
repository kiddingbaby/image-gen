package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func newMCPTestServiceWithStore(t *testing.T, baseURL string) (*mcpService, string) {
	t.Helper()
	stateDir := t.TempDir()
	store, err := newArtifactStore(stateDir, 30, defaultAuditMaxBytes)
	if err != nil {
		t.Fatalf("newArtifactStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	service := newMCPTestService(t, baseURL)
	service.store = store
	return service, stateDir
}

func decodeStructured(t *testing.T, result *mcp.CallToolResult, out any) {
	t.Helper()
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("unmarshal structured content: %v; raw=%s", err, raw)
	}
}

func readAuditRecords(t *testing.T, stateDir string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(stateDir, "audit.jsonl"))
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	records := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("invalid audit line %q: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

func TestArtifactStoreSaveResolveAndDedup(t *testing.T) {
	stateDir := t.TempDir()
	store, err := newArtifactStore(stateDir, 30, defaultAuditMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	data := []byte("not-a-real-png-but-bytes")
	first, err := store.Save(data, "png")
	if err != nil {
		t.Fatal(err)
	}
	if len(first.ID) != 16 || len(first.SHA256) != 64 {
		t.Fatalf("artifact=%+v", first)
	}
	if first.Bytes != len(data) || first.Format != "png" {
		t.Fatalf("artifact=%+v", first)
	}
	if _, err := os.Stat(first.Path); err != nil {
		t.Fatalf("artifact file missing: %v", err)
	}
	if !strings.HasPrefix(first.Path, filepath.Join(stateDir, "artifacts")) {
		t.Fatalf("path=%s", first.Path)
	}

	second, err := store.Save(data, "png")
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID || second.Path != first.Path {
		t.Fatalf("dedup failed: %+v vs %+v", first, second)
	}

	path, err := store.Resolve(first.ID)
	if err != nil || path != first.Path {
		t.Fatalf("resolve=%q err=%v", path, err)
	}

	for _, bad := range []string{"", "zz", "../etc/passwd", strings.Repeat("a", 17), "0123456789abcdef0"} {
		if _, err := store.Resolve(bad); err == nil {
			t.Errorf("Resolve(%q) expected error", bad)
		}
	}
	if _, err := store.Resolve(strings.Repeat("0", 16)); err == nil {
		t.Error("Resolve(unknown) expected error")
	}
}

func TestArtifactStoreCleanupRemovesExpiredOnly(t *testing.T) {
	store, err := newArtifactStore(t.TempDir(), 30, defaultAuditMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	old, err := store.Save([]byte("old"), "png")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := store.Save([]byte("fresh"), "png")
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-31 * 24 * time.Hour)
	if err := os.Chtimes(old.Path, past, past); err != nil {
		t.Fatal(err)
	}

	removed, err := store.Cleanup(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed=%d", removed)
	}
	if _, err := os.Stat(old.Path); !os.IsNotExist(err) {
		t.Fatalf("expired artifact still present: %v", err)
	}
	if _, err := os.Stat(fresh.Path); err != nil {
		t.Fatalf("fresh artifact removed: %v", err)
	}

	// retention 0 表示不清理。
	keepStore, err := newArtifactStore(t.TempDir(), 0, defaultAuditMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = keepStore.Close() })
	kept, err := keepStore.Save([]byte("keep"), "png")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(kept.Path, past, past); err != nil {
		t.Fatal(err)
	}
	if removed, err := keepStore.Cleanup(time.Now()); err != nil || removed != 0 {
		t.Fatalf("retention=0 removed=%d err=%v", removed, err)
	}
}

func TestArtifactStoreAuditWritesJSONLines(t *testing.T) {
	stateDir := t.TempDir()
	store, err := newArtifactStore(stateDir, 30, defaultAuditMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	for _, status := range []string{"succeeded", "failed"} {
		if err := store.Audit(auditRecord{
			SchemaVersion: auditSchemaVersion,
			Time:          time.Now().Format(time.RFC3339),
			Tool:          "generate_image",
			Status:        status,
			PromptSHA256:  promptSHA256("一只猫"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	records := readAuditRecords(t, stateDir)
	if len(records) != 2 {
		t.Fatalf("records=%v", records)
	}
	if records[0]["tool"] != "generate_image" || records[1]["status"] != "failed" {
		t.Fatalf("records=%v", records)
	}
	if records[0]["prompt_sha256"] != promptSHA256("一只猫") {
		t.Fatalf("prompt hash=%v", records[0]["prompt_sha256"])
	}
}

func TestMCPGenerateStoresArtifactAndAudit(t *testing.T) {
	resetEnv(t)
	gateway := newFakeImageGateway(t)
	defer gateway.Close()
	service, stateDir := newMCPTestServiceWithStore(t, gateway.URL)
	session := connectMCPTestClient(t, service.server())

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "generate_image",
		Arguments: map[string]any{
			"prompt": "一只橘猫",
			"model":  "image-test",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("tool error: %s", textContent(t, result))
	}

	var out struct {
		Status string `json:"status"`
		Images []struct {
			Path       string `json:"path"`
			ArtifactID string `json:"artifact_id"`
			SHA256     string `json:"sha256"`
			Bytes      int    `json:"bytes"`
		} `json:"images"`
	}
	decodeStructured(t, result, &out)
	if out.Status != "succeeded" || len(out.Images) != 1 {
		t.Fatalf("output=%+v", out)
	}
	image := out.Images[0]
	if len(image.ArtifactID) != 16 || len(image.SHA256) != 64 {
		t.Fatalf("image=%+v", image)
	}
	if !strings.HasPrefix(image.Path, filepath.Join(stateDir, "artifacts")) {
		t.Fatalf("path=%s", image.Path)
	}
	if _, err := os.Stat(image.Path); err != nil {
		t.Fatalf("artifact missing: %v", err)
	}
	if !strings.Contains(textContent(t, result), "artifact="+image.ArtifactID) {
		t.Fatalf("text=%q", textContent(t, result))
	}

	records := readAuditRecords(t, stateDir)
	if len(records) != 1 || records[0]["tool"] != "generate_image" || records[0]["status"] != "succeeded" {
		t.Fatalf("audit=%v", records)
	}
	if records[0]["model"] != "image-test" {
		t.Fatalf("audit model=%v", records[0]["model"])
	}
}

func TestMCPEditByArtifactID(t *testing.T) {
	resetEnv(t)
	gateway := newFakeImageGateway(t)
	defer gateway.Close()
	service, _ := newMCPTestServiceWithStore(t, gateway.URL)
	session := connectMCPTestClient(t, service.server())

	generated, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "generate_image",
		Arguments: map[string]any{"prompt": "一只橘猫", "model": "image-test"},
	})
	if err != nil || generated.IsError {
		t.Fatalf("generate: err=%v result=%v", err, generated)
	}
	var gen struct {
		Images []struct {
			ArtifactID string `json:"artifact_id"`
		} `json:"images"`
	}
	decodeStructured(t, generated, &gen)
	if len(gen.Images) != 1 || gen.Images[0].ArtifactID == "" {
		t.Fatalf("generated=%+v", gen)
	}

	edited, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "edit_image",
		Arguments: map[string]any{
			"prompt":       "改成雨夜",
			"artifact_ids": []any{gen.Images[0].ArtifactID},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edited.IsError {
		t.Fatalf("edit error: %s", textContent(t, edited))
	}
	var edit struct {
		Status string `json:"status"`
		Images []struct {
			ArtifactID string `json:"artifact_id"`
		} `json:"images"`
	}
	decodeStructured(t, edited, &edit)
	if edit.Status != "succeeded" || len(edit.Images) != 1 {
		t.Fatalf("edit output=%+v", edit)
	}
}

func TestMCPHTTPHandlerHealthAndBearAuth(t *testing.T) {
	service := newMCPTestService(t, "http://127.0.0.1:1/v1")
	handler := service.httpHandler("secret")

	for _, path := range []string{"/health", "/healthz"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d", path, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no auth status=%d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized {
		t.Fatalf("with auth still unauthorized")
	}
}

func TestMCPFailureAuditRecordsErrorContract(t *testing.T) {
	resetEnv(t)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream exploded"}}`))
	}))
	defer gateway.Close()
	service, stateDir := newMCPTestServiceWithStore(t, gateway.URL)
	service.root.timeout = 5 * time.Second
	session := connectMCPTestClient(t, service.server())

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "generate_image",
		Arguments: map[string]any{"prompt": "猫", "model": "m"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError {
		t.Fatalf("expected tool error, got %v", result.Content)
	}
	records := readAuditRecords(t, stateDir)
	if len(records) != 1 {
		t.Fatalf("audit=%v", records)
	}
	record := records[0]
	if record["status"] != "failed" || record["tool"] != "generate_image" {
		t.Fatalf("record=%v", record)
	}
	auditErr, ok := record["error"].(map[string]any)
	if !ok {
		t.Fatalf("error field=%v", record["error"])
	}
	if auditErr["exit_code"] != float64(exitUpstream) {
		t.Fatalf("exit_code=%v want %d", auditErr["exit_code"], exitUpstream)
	}
	if auditErr["stage"] == "" || auditErr["stage"] == nil {
		t.Fatalf("stage missing: %v", auditErr)
	}
	if auditErr["generation_status"] == nil {
		t.Fatalf("generation_status missing: %v", auditErr)
	}
}

func TestArtifactStoreAuditRotation(t *testing.T) {
	stateDir := t.TempDir()
	store, err := newArtifactStore(stateDir, 30, 300)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	for i := 0; i < 8; i++ {
		if err := store.Audit(auditRecord{
			SchemaVersion: auditSchemaVersion,
			Time:          time.Now().Format(time.RFC3339),
			Tool:          "generate_image",
			Status:        "succeeded",
			PromptSHA256:  promptSHA256("猫"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "audit.jsonl.1")); err != nil {
		t.Fatalf("rotated audit missing: %v", err)
	}
	info, err := os.Stat(filepath.Join(stateDir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() >= 300 {
		t.Fatalf("audit size=%d still over limit", info.Size())
	}
}

func TestMCPRejectsStdinPrompt(t *testing.T) {
	resetEnv(t)
	gateway := newFakeImageGateway(t)
	defer gateway.Close()
	service, stateDir := newMCPTestServiceWithStore(t, gateway.URL)
	session := connectMCPTestClient(t, service.server())

	variants := []string{"-", " - ", "- ", " -", "\t-\n"}
	for _, prompt := range variants {
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "generate_image",
			Arguments: map[string]any{"prompt": prompt},
		})
		if err != nil {
			t.Fatalf("prompt %q: %v", prompt, err)
		}
		if !result.IsError {
			t.Fatalf("prompt %q: expected tool error, got %v", prompt, result.Content)
		}
		if text := textContent(t, result); !strings.Contains(text, "stdin") {
			t.Fatalf("prompt %q error=%q", prompt, text)
		}
	}
	records := readAuditRecords(t, stateDir)
	if len(records) != len(variants) {
		t.Fatalf("audit records=%d want %d", len(records), len(variants))
	}
	for _, record := range records {
		if record["status"] != "failed" {
			t.Fatalf("record=%v", record)
		}
	}
}

func TestMCPPersistFailureKeepsGeneratedFiles(t *testing.T) {
	resetEnv(t)
	gateway := newFakeImageGateway(t)
	defer gateway.Close()
	service, _ := newMCPTestServiceWithStore(t, gateway.URL)

	// 把产物目录指向普通文件，制造留存失败。
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	service.store.dir = blocked

	before, _ := filepath.Glob(filepath.Join(os.TempDir(), "image-gen-mcp-*"))
	session := connectMCPTestClient(t, service.server())
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "generate_image",
		Arguments: map[string]any{"prompt": "猫", "model": "m"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError {
		t.Fatalf("expected persist error, got %v", result.Content)
	}
	text := textContent(t, result)
	if !strings.Contains(text, "保留在") {
		t.Fatalf("error=%q", text)
	}

	after, _ := filepath.Glob(filepath.Join(os.TempDir(), "image-gen-mcp-*"))
	kept := ""
	for _, dir := range after {
		found := false
		for _, old := range before {
			if dir == old {
				found = true
			}
		}
		if !found {
			kept = dir
		}
	}
	if kept == "" {
		t.Fatal("expected kept temp directory")
	}
	t.Cleanup(func() { _ = os.RemoveAll(kept) })
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("kept dir missing: %v", err)
	}
}

func TestMCPOutputPathOnlyWithExplicitDir(t *testing.T) {
	resetEnv(t)
	gateway := newFakeImageGateway(t)
	defer gateway.Close()
	service, _ := newMCPTestServiceWithStore(t, gateway.URL)
	session := connectMCPTestClient(t, service.server())

	type imageItem struct {
		Path       string `json:"path"`
		OutputPath string `json:"output_path"`
	}
	var first struct {
		Images []imageItem `json:"images"`
	}
	generated, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "generate_image",
		Arguments: map[string]any{"prompt": "猫", "model": "m"},
	})
	if err != nil || generated.IsError {
		t.Fatalf("generate: err=%v result=%v", err, generated)
	}
	decodeStructured(t, generated, &first)
	if len(first.Images) != 1 || first.Images[0].OutputPath != "" {
		t.Fatalf("unexpected output_path without explicit dir: %+v", first.Images)
	}

	outDir := t.TempDir()
	var second struct {
		Images []imageItem `json:"images"`
	}
	generated, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "generate_image",
		Arguments: map[string]any{"prompt": "猫", "model": "m", "output_dir": outDir},
	})
	if err != nil || generated.IsError {
		t.Fatalf("generate with dir: err=%v result=%v", err, generated)
	}
	decodeStructured(t, generated, &second)
	if len(second.Images) != 1 || second.Images[0].OutputPath == "" {
		t.Fatalf("expected output_path: %+v", second.Images)
	}
	if _, err := os.Stat(second.Images[0].OutputPath); err != nil {
		t.Fatalf("output_path missing: %v", err)
	}
}

func TestMCPHTTPTokenPolicy(t *testing.T) {
	t.Setenv("IMAGE_GEN_SERVICE_TOKEN", "")
	service := newMCPTestService(t, "http://127.0.0.1:1/v1")

	if token := service.httpServiceToken(); token != "" {
		t.Fatalf("unexpected token %q", token)
	}
	if _, err := service.resolveHTTPToken(); err == nil {
		t.Fatal("expected error without token and without allow-unauthenticated")
	}

	service.root.mcpAllowUnauth = true
	if token, err := service.resolveHTTPToken(); err != nil || token != "" {
		t.Fatalf("allow-unauthenticated token=%q err=%v", token, err)
	}

	service.root.mcpAllowUnauth = false
	service.root.mcpToken = "flag-token"
	if token, err := service.resolveHTTPToken(); err != nil || token != "flag-token" {
		t.Fatalf("flag token=%q err=%v", token, err)
	}

	service.root.mcpToken = ""
	t.Setenv("IMAGE_GEN_SERVICE_TOKEN", "env-token")
	if token, err := service.resolveHTTPToken(); err != nil || token != "env-token" {
		t.Fatalf("env token=%q err=%v", token, err)
	}
}

func TestArtifactStoreAuditRotationFailureKeepsWriting(t *testing.T) {
	stateDir := t.TempDir()
	store, err := newArtifactStore(stateDir, 30, 1000)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	record := auditRecord{
		SchemaVersion: auditSchemaVersion,
		Time:          time.Now().Format(time.RFC3339),
		Tool:          "generate_image",
		Status:        "succeeded",
		PromptSHA256:  promptSHA256("猫"),
	}
	if err := store.Audit(record); err != nil {
		t.Fatal(err)
	}

	// 让下一次写入触发轮转，并把 .1 占成非空目录使 rename 失败。
	if err := os.MkdirAll(filepath.Join(stateDir, "audit.jsonl.1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "audit.jsonl.1", "block"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	store.auditBytes = store.auditMaxBytes

	if err := store.Audit(record); err == nil {
		t.Fatal("expected rotation error")
	} else if !strings.Contains(err.Error(), "轮转审计日志失败") {
		t.Fatalf("unexpected error: %v", err)
	}

	// 轮转失败后仍要继续写；后续写入不再尝试轮转。
	if err := store.Audit(record); err != nil {
		t.Fatalf("follow-up audit: %v", err)
	}
	records := readAuditRecords(t, stateDir)
	if len(records) != 3 {
		t.Fatalf("records=%d want 3", len(records))
	}
}
