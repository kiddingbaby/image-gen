package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func buildE2EBinary(t *testing.T) string {
	t.Helper()
	name := "image-gen"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", binary, ".")
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build binary: %v %s", err, out)
	}
	return binary
}

type e2eStdio struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan string
	stderr *bytes.Buffer
}

func startE2EStdio(t *testing.T, binary, gatewayURL, stateDir string) *e2eStdio {
	t.Helper()
	cmd := exec.Command(binary, "mcp",
		"--config", filepath.Join(t.TempDir(), "missing.toml"),
		"--base-url", gatewayURL,
		"--state-dir", stateDir,
	)
	cmd.Env = append(os.Environ(), "IMAGE_GEN_API_KEY=test-key")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	e := &e2eStdio{t: t, cmd: cmd, stdin: stdin, lines: make(chan string, 32), stderr: new(bytes.Buffer)}
	cmd.Stderr = e.stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(e.stop)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			e.lines <- scanner.Text()
		}
		close(e.lines)
	}()
	return e
}

func (e *e2eStdio) send(payload string) {
	e.t.Helper()
	if _, err := io.WriteString(e.stdin, payload+"\n"); err != nil {
		e.t.Fatalf("write stdin: %v", err)
	}
}

// next 读取一条 JSON-RPC 消息并断言 id 匹配；任何多余/非 JSON 输出都直接失败。
func (e *e2eStdio) next(wantID float64) map[string]any {
	e.t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		select {
		case line, ok := <-e.lines:
			if !ok {
				e.t.Fatalf("stdout closed before response id=%v; stderr=%s", wantID, e.stderr.String())
			}
			var message map[string]any
			if err := json.Unmarshal([]byte(line), &message); err != nil {
				e.t.Fatalf("non JSON-RPC stdout line %q; stderr=%s", line, e.stderr.String())
			}
			if id, _ := message["id"].(float64); id != wantID {
				e.t.Fatalf("unexpected message id=%v want=%v line=%s", message["id"], wantID, line)
			}
			return message
		case <-deadline:
			e.t.Fatalf("timeout waiting for response id=%v; stderr=%s", wantID, e.stderr.String())
		}
	}
}

func (e *e2eStdio) initialize() {
	e.t.Helper()
	e.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"0"}}}`)
	message := e.next(1)
	if rpcErr, ok := message["error"]; ok {
		e.t.Fatalf("initialize failed: %v", rpcErr)
	}
	result, _ := message["result"].(map[string]any)
	serverInfo, _ := result["serverInfo"].(map[string]any)
	if serverInfo["name"] != "image-gen" {
		e.t.Fatalf("serverInfo=%v", serverInfo)
	}
	e.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
}

func (e *e2eStdio) toolResult(id float64, name string, args map[string]any) map[string]any {
	e.t.Helper()
	params, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		e.t.Fatal(err)
	}
	e.send(string(params))
	message := e.next(id)
	if rpcErr, ok := message["error"]; ok {
		e.t.Fatalf("%s JSON-RPC error: %v", name, rpcErr)
	}
	result, _ := message["result"].(map[string]any)
	return result
}

func (e *e2eStdio) stop() {
	if e.cmd.ProcessState != nil {
		return
	}
	_ = e.stdin.Close()
	done := make(chan struct{})
	go func() {
		_ = e.cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = e.cmd.Process.Kill()
		<-done
	}
	// 收尾：断言进程结束前 stdout 剩余内容也全是合法 JSON-RPC。
	for line := range e.lines {
		var message map[string]any
		if err := json.Unmarshal([]byte(line), &message); err != nil {
			e.t.Fatalf("non JSON-RPC trailing stdout %q; stderr=%s", line, e.stderr.String())
		}
	}
}

type bearerRoundTripper struct{ token string }

func (b bearerRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(clone)
}

func freeAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func waitForHealth(t *testing.T, baseURL string) {
	t.Helper()
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		response, err := client.Get(baseURL + "/health")
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("server health not ready: %s", baseURL)
}

type e2eHTTP struct {
	t    *testing.T
	cmd  *exec.Cmd
	base string
}

func startE2EHTTP(t *testing.T, binary, gatewayURL, stateDir, token string) *e2eHTTP {
	t.Helper()
	addr := freeAddr(t)
	cmd := exec.Command(binary, "mcp",
		"--transport", "http",
		"--addr", addr,
		"--service-token", token,
		"--config", filepath.Join(t.TempDir(), "missing.toml"),
		"--base-url", gatewayURL,
		"--state-dir", stateDir,
	)
	cmd.Env = append(os.Environ(), "IMAGE_GEN_API_KEY=test-key")
	stderr := new(bytes.Buffer)
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start http server: %v", err)
	}
	e := &e2eHTTP{t: t, cmd: cmd, base: "http://" + addr}
	t.Cleanup(e.stop)
	waitForHealth(t, e.base)
	return e
}

func (e *e2eHTTP) stop() {
	if e.cmd.ProcessState != nil {
		return
	}
	_ = e.cmd.Process.Kill()
	_ = e.cmd.Wait()
}

func resultText(t *testing.T, result map[string]any) string {
	t.Helper()
	content, _ := result["content"].([]any)
	for _, item := range content {
		entry, _ := item.(map[string]any)
		if entry["type"] == "text" {
			text, _ := entry["text"].(string)
			return text
		}
	}
	t.Fatalf("no text content in result: %v", result)
	return ""
}

func structuredImages(t *testing.T, structured any) []map[string]any {
	t.Helper()
	raw, err := json.Marshal(structured)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Images []map[string]any `json:"images"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("structured content: %v raw=%s", err, raw)
	}
	return payload.Images
}

func artifactFiles(t *testing.T, stateDir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(stateDir, "artifacts", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestE2EStdioMCPFullFlow(t *testing.T) {
	resetEnv(t)
	gateway := newFakeImageGateway(t)
	defer gateway.Close()
	binary := buildE2EBinary(t)
	stateDir := t.TempDir()
	e := startE2EStdio(t, binary, gateway.URL, stateDir)
	e.initialize()

	e.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	toolsMessage := e.next(2)
	toolsResult, _ := toolsMessage["result"].(map[string]any)
	toolList, _ := toolsResult["tools"].([]any)
	names := map[string]bool{}
	for _, item := range toolList {
		tool, _ := item.(map[string]any)
		name, _ := tool["name"].(string)
		names[name] = true
	}
	for _, want := range []string{"generate_image", "edit_image", "list_models"} {
		if !names[want] {
			t.Fatalf("missing tool %q in %v", want, names)
		}
	}

	generated := e.toolResult(3, "generate_image", map[string]any{"prompt": "一只橘猫", "model": "image-test"})
	if generated["isError"] == true {
		t.Fatalf("generate error: %s", resultText(t, generated))
	}
	generatedImages := structuredImages(t, generated["structuredContent"])
	if len(generatedImages) != 1 {
		t.Fatalf("generated images=%v", generatedImages)
	}
	artifactID, _ := generatedImages[0]["artifact_id"].(string)
	artifactPath, _ := generatedImages[0]["path"].(string)
	artifactSHA, _ := generatedImages[0]["sha256"].(string)
	if artifactID == "" || artifactPath == "" || artifactSHA == "" {
		t.Fatalf("generated image=%v", generatedImages[0])
	}
	if got := fileSHA256(t, artifactPath); got != artifactSHA {
		t.Fatalf("sha mismatch: file=%s reported=%s", got, artifactSHA)
	}
	if !strings.Contains(resultText(t, generated), "artifact="+artifactID) {
		t.Fatalf("text=%q", resultText(t, generated))
	}

	edited := e.toolResult(4, "edit_image", map[string]any{"prompt": "改成雨夜", "artifact_ids": []any{artifactID}})
	if edited["isError"] == true {
		t.Fatalf("edit error: %s", resultText(t, edited))
	}
	if images := structuredImages(t, edited["structuredContent"]); len(images) != 1 {
		t.Fatalf("edited images=%v", images)
	}

	models := e.toolResult(5, "list_models", map[string]any{"keyword": "gpt-image"})
	if models["isError"] == true {
		t.Fatalf("models error: %s", resultText(t, models))
	}
	if text := resultText(t, models); !strings.Contains(text, "gpt-image-test") {
		t.Fatalf("models text=%q", text)
	}

	e.stop()

	if files := artifactFiles(t, stateDir); len(files) < 1 {
		t.Fatalf("no artifacts stored: %v", files)
	}
	records := readAuditRecords(t, stateDir)
	if len(records) != 2 {
		t.Fatalf("audit records=%d want 2: %v", len(records), records)
	}
	if records[0]["tool"] != "generate_image" || records[1]["tool"] != "edit_image" {
		t.Fatalf("audit tools=%v", records)
	}
}

func TestE2EHTTPMCPFullFlow(t *testing.T) {
	resetEnv(t)
	gateway := newFakeImageGateway(t)
	defer gateway.Close()
	binary := buildE2EBinary(t)
	stateDir := t.TempDir()
	token := "e2e-token"
	server := startE2EHTTP(t, binary, gateway.URL, stateDir, token)

	// 无 token 的 `/mcp` 必须 401。
	unauthClient := &http.Client{Timeout: 5 * time.Second}
	response, err := unauthClient.Post(server.base+"/mcp", "application/json",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"unauth","version":"0"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", response.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             server.base + "/mcp",
		HTTPClient:           &http.Client{Transport: bearerRoundTripper{token: token}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"generate_image", "edit_image", "list_models"} {
		if !names[want] {
			t.Fatalf("missing tool %q in %v", want, names)
		}
	}

	generated, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "generate_image",
		Arguments: map[string]any{"prompt": "一只橘猫", "model": "image-test"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if generated.IsError {
		t.Fatalf("generate error: %v", generated.Content)
	}
	generatedImages := structuredImages(t, generated.StructuredContent)
	if len(generatedImages) != 1 {
		t.Fatalf("generated images=%v", generatedImages)
	}
	artifactID, _ := generatedImages[0]["artifact_id"].(string)
	if artifactID == "" {
		t.Fatalf("generated image=%v", generatedImages[0])
	}

	edited, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "edit_image",
		Arguments: map[string]any{"prompt": "改成雨夜", "artifact_ids": []any{artifactID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edited.IsError {
		t.Fatalf("edit error: %v", edited.Content)
	}
	if err := session.Close(); err != nil {
		t.Logf("session close: %v", err)
	}
	server.stop()

	if files := artifactFiles(t, stateDir); len(files) < 1 {
		t.Fatalf("no artifacts stored: %v", files)
	}
	records := readAuditRecords(t, stateDir)
	if len(records) != 2 {
		t.Fatalf("audit records=%d want 2: %v", len(records), records)
	}
}

func TestE2EStdioUpstreamErrorNoRetry(t *testing.T) {
	resetEnv(t)
	var calls atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream exploded"}}`))
	}))
	defer gateway.Close()
	binary := buildE2EBinary(t)
	stateDir := t.TempDir()
	e := startE2EStdio(t, binary, gateway.URL, stateDir)
	e.initialize()

	result := e.toolResult(2, "generate_image", map[string]any{"prompt": "猫", "model": "m"})
	if result["isError"] != true {
		t.Fatalf("expected error, got %v", result)
	}
	text := resultText(t, result)
	if !strings.Contains(text, "退出码 5") || !strings.Contains(text, "[upstream_error/request]") ||
		!strings.Contains(text, "generation_status=unknown") {
		t.Fatalf("error text=%q", text)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls=%d want 1 (no retry)", got)
	}

	e.stop()
	records := readAuditRecords(t, stateDir)
	if len(records) != 1 {
		t.Fatalf("audit=%v", records)
	}
	auditErr, _ := records[0]["error"].(map[string]any)
	if auditErr["exit_code"] != float64(exitUpstream) {
		t.Fatalf("audit error=%v", auditErr)
	}
}
