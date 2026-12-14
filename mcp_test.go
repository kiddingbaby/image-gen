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

func newMCPTestService(t *testing.T, baseURL string) *mcpService {
	t.Helper()
	return &mcpService{root: &options{
		configPath: filepath.Join(t.TempDir(), "missing.toml"),
		baseURL:    baseURL,
		timeout:    30 * time.Second,
	}}
}

func connectMCPTestClient(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	go func() {
		_ = srv.Run(ctx, serverTransport)
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func newFakeImageGateway(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/images/generations", "/v1/images/edits":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []any{map[string]any{"b64_json": samplePNGB64}},
			})
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []any{map[string]any{"id": "gpt-image-test", "mode": "image_generation"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

func textContent(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if len(result.Content) == 0 {
		t.Fatal("no content")
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("first content is %T, want text", result.Content[0])
	}
	return text.Text
}

func TestMCPToolsList(t *testing.T) {
	resetEnv(t)
	service := newMCPTestService(t, "http://127.0.0.1:1/v1")
	service.root.timeout = time.Second
	session := connectMCPTestClient(t, service.server())

	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(tools.Tools))
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	want := map[string]bool{"generate_image": false, "edit_image": false, "list_models": false}
	for _, name := range names {
		if _, ok := want[name]; !ok {
			t.Fatalf("unexpected tool %q in %v", name, names)
		}
		want[name] = true
	}
	for name, seen := range want {
		if !seen {
			t.Fatalf("tool %q missing from %v", name, names)
		}
	}
}

func TestMCPGenerateWritesImage(t *testing.T) {
	resetEnv(t)
	gateway := newFakeImageGateway(t)
	defer gateway.Close()
	service := newMCPTestService(t, gateway.URL)
	session := connectMCPTestClient(t, service.server())

	outDir := t.TempDir()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "generate_image",
		Arguments: map[string]any{
			"prompt":     "一只橘猫",
			"model":      "image-test",
			"output_dir": outDir,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("tool error: %s", textContent(t, result))
	}
	text := textContent(t, result)
	if !strings.Contains(text, "已生成 1 张") || !strings.Contains(text, outDir) {
		t.Fatalf("text=%q", text)
	}
	// 小图应作为 image content 返回。
	if len(result.Content) < 2 {
		t.Fatalf("content=%v", result.Content)
	}
	if _, ok := result.Content[1].(*mcp.ImageContent); !ok {
		t.Fatalf("second content is %T, want image", result.Content[1])
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("files=%v", entries)
	}
	raw, err := os.ReadFile(filepath.Join(outDir, entries[0].Name()))
	if err != nil || len(raw) == 0 {
		t.Fatalf("read image: %v", err)
	}
}

func TestMCPEditUsesLocalImage(t *testing.T) {
	resetEnv(t)
	source := writeEditPNG(t, "source.png", 2, 1, true)
	gateway := newFakeImageGateway(t)
	defer gateway.Close()
	service := newMCPTestService(t, gateway.URL)
	session := connectMCPTestClient(t, service.server())

	outDir := t.TempDir()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "edit_image",
		Arguments: map[string]any{
			"prompt":     "改成雨夜",
			"images":     []any{source},
			"output_dir": outDir,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("tool error: %s", textContent(t, result))
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("files=%v", entries)
	}
}

func TestMCPToolErrorCarriesExitCode(t *testing.T) {
	resetEnv(t)
	service := newMCPTestService(t, "http://127.0.0.1:1/v1")
	service.root.timeout = time.Second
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
	text := textContent(t, result)
	if !strings.Contains(text, "退出码") {
		t.Fatalf("error text=%q", text)
	}
}

func TestMCPEmptyPromptDoesNotReadStdin(t *testing.T) {
	resetEnv(t)
	service := newMCPTestService(t, "http://127.0.0.1:1/v1")
	session := connectMCPTestClient(t, service.server())

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "generate_image",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || !strings.Contains(textContent(t, result), "prompt") {
		t.Fatalf("result=%v", result)
	}
}

func TestMCPModels(t *testing.T) {
	resetEnv(t)
	gateway := newFakeImageGateway(t)
	defer gateway.Close()
	service := newMCPTestService(t, gateway.URL)
	session := connectMCPTestClient(t, service.server())

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "list_models",
		Arguments: map[string]any{"keyword": "gpt-image"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("tool error: %s", textContent(t, result))
	}
	if !strings.Contains(textContent(t, result), "gpt-image-test") {
		t.Fatalf("text=%q", textContent(t, result))
	}
}

func TestMCPHTTPBearerAuth(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	handler := bearerAuth("secret", inner)
	for _, c := range []struct {
		name   string
		header string
		want   int
	}{
		{"missing", "", http.StatusUnauthorized},
		{"wrong", "Bearer nope", http.StatusUnauthorized},
		{"ok", "Bearer secret", http.StatusNoContent},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			if c.header != "" {
				req.Header.Set("Authorization", c.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Fatalf("status=%d want %d", rec.Code, c.want)
			}
		})
	}

	// 空 token 时直接放行（仅本机使用）。
	pass := bearerAuth("", inner)
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rec := httptest.NewRecorder()
	pass.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("no-token status=%d", rec.Code)
	}
}
