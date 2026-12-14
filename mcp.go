package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

const (
	mcpDefaultTransport  = "stdio"
	mcpDefaultAddr       = "127.0.0.1:8090"
	mcpDefaultPath       = "/mcp"
	mcpInlineImageLimit  = 1 << 20 // 超过这个大小的图只回路径，不塞进 MCP content
	mcpMaxRequestBody    = 64 << 20
	mcpReadHeaderTimeout = 10 * time.Second
)

// mcpExitHints 把 CLI 的退出码翻译成 agent 能直接执行的下一步。
var mcpExitHints = map[int]string{
	exitUsage:    "参数错误，改完再试。",
	exitConfig:   "先运行 `image-gen init`，或设置 IMAGE_GEN_BASE_URL / IMAGE_GEN_API_KEY。",
	exitNetwork:  "网络错误；超时不代表没生成，先核对输出目录再决定是否重试。",
	exitUpstream: "上游返回错误，按错误信息调整，不要自动重发。",
	130:          "调用已取消。",
}

func newMCPCmd(o *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "mcp",
		Short:         "以 MCP server 运行（stdio 或 streamable HTTP）",
		Long:          mcpLong,
		Example:       mcpExamples,
		Args:          noArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmdMCP(o)
		},
	}
	cmd.Flags().StringVar(&o.mcpTransport, "transport", mcpDefaultTransport, "传输方式：stdio 或 http")
	cmd.Flags().StringVar(&o.mcpAddr, "addr", mcpDefaultAddr, "HTTP 监听地址（--transport http 时生效）")
	cmd.Flags().StringVar(&o.mcpPath, "path", mcpDefaultPath, "HTTP MCP 路径（--transport http 时生效）")
	cmd.Flags().StringVar(&o.mcpToken, "service-token", "", "HTTP 服务的 Bearer token；也可用 IMAGE_GEN_SERVICE_TOKEN")
	return cmd
}

const mcpLong = `把生成、编辑和模型列表暴露成 MCP 工具。

stdio（默认）供客户端作为子进程拉起：
  image-gen mcp

streamable HTTP 供远程客户端或网关连接；--service-token 设置后要求
Authorization: Bearer <token>：
  image-gen mcp --transport http --addr 127.0.0.1:8090 --path /mcp

工具直接复用 CLI 的配置解析、请求和落盘逻辑，配置文件与环境变量与 CLI 相同。`

const mcpExamples = `  image-gen mcp
  image-gen mcp --transport http --addr 127.0.0.1:8090
  IMAGE_GEN_SERVICE_TOKEN=secret image-gen mcp --transport http`

func cmdMCP(o *options) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	service := &mcpService{root: o}
	switch strings.TrimSpace(o.mcpTransport) {
	case "stdio":
		return service.server().Run(ctx, &mcp.StdioTransport{})
	case "http":
		return service.runHTTP(ctx)
	default:
		return withExit(exitUsage, fmt.Errorf("--transport 必须是 stdio 或 http，收到 %q", o.mcpTransport))
	}
}

// mcpService 持有 root 选项（配置文件路径、base-url、超时等），每次工具调用
// 再基于它构造独立的 options，避免并发调用互相污染。
type mcpService struct {
	root *options
}

func (s *mcpService) server() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "image-gen",
		Version: effectiveVersion(),
	}, nil)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "generate_image",
		Description: "通过兼容 OpenAI Images API 的网关生成图片并落盘。" +
			"返回图片的绝对路径；小图会同时作为 image content 返回，便于客户端直接显示。",
	}, s.generate)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "edit_image",
		Description: "编辑本地图片或引用图，另存新文件并返回绝对路径。" +
			"本地路径按 images → image_urls → image_file_ids 的顺序提交。",
	}, s.edit)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_models",
		Description: "列出网关可用的图像模型，可按关键词过滤。",
	}, s.models)

	return srv
}

type mcpImageItem struct {
	Path   string `json:"path"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Bytes  int    `json:"bytes,omitempty"`
	Format string `json:"format,omitempty"`
}

type mcpImageOutput struct {
	Status    string         `json:"status"`
	Operation string         `json:"operation,omitempty"`
	Model     string         `json:"model,omitempty"`
	RequestID string         `json:"request_id,omitempty"`
	Images    []mcpImageItem `json:"images,omitempty"`
	Warnings  []string       `json:"warnings,omitempty"`
}

type mcpModelsOutput struct {
	CapabilityDeclared bool     `json:"capability_declared"`
	Models             []string `json:"models"`
}

type mcpImageInput struct {
	Prompt             string `json:"prompt" jsonschema:"画面描述或修改要求，越具体越好"`
	Model              string `json:"model,omitempty" jsonschema:"模型名；省略时用配置里的默认模型"`
	Size               string `json:"size,omitempty" jsonschema:"尺寸，如 1024x1024；省略时用配置默认或上游 auto"`
	Quality            string `json:"quality,omitempty" jsonschema:"质量：low/medium/high/xhigh/max/auto"`
	Background         string `json:"background,omitempty" jsonschema:"背景：transparent/opaque/auto"`
	Format             string `json:"format,omitempty" jsonschema:"输出格式：png/jpeg/webp/gif/svg"`
	OutputCompression  *int   `json:"output_compression,omitempty" jsonschema:"压缩 0-100，仅 jpeg/webp"`
	Moderation         string `json:"moderation,omitempty" jsonschema:"审核：auto/low"`
	Count              int    `json:"count,omitempty" jsonschema:"生成张数 1-10，默认 1"`
	OutputDir          string `json:"output_dir,omitempty" jsonschema:"输出目录；省略时用配置的 out_dir 或当前目录"`
	Complexity         string `json:"complexity,omitempty" jsonschema:"复杂度：low/medium/high"`
	FrameCount         int    `json:"frame_count,omitempty" jsonschema:"GIF 帧数 2-16"`
	FrameDurationMS    int    `json:"frame_duration_ms,omitempty" jsonschema:"GIF 帧间隔毫秒，至少 20"`
	SafetyIdentifier   string `json:"safety_identifier,omitempty" jsonschema:"安全标识，最多 128 个字符"`
	User               string `json:"user,omitempty" jsonschema:"已弃用的用户标识"`
	ResponseFormat     string `json:"response_format,omitempty" jsonschema:"旧模型兼容：url/b64_json"`
	Style              string `json:"style,omitempty" jsonschema:"旧模型兼容：vivid/natural"`
	InputFidelity      string `json:"input_fidelity,omitempty" jsonschema:"输入保真度：high/low（编辑用）"`
	SVGModel           string `json:"svg_model,omitempty" jsonschema:"SVG 编写模型，独立于 model"`
	SVGReasoningEffort string `json:"svg_reasoning_effort,omitempty" jsonschema:"SVG 推理档位"`
}

type mcpEditInput struct {
	mcpImageInput
	Images       []string `json:"images,omitempty" jsonschema:"1-16 张本地 PNG/JPEG/WebP 路径"`
	ImageURLs    []string `json:"image_urls,omitempty" jsonschema:"HTTP(S) URL 或 data URL 引用图"`
	ImageFileIDs []string `json:"image_file_ids,omitempty" jsonschema:"已上传的 File ID 引用图"`
	Mask         string   `json:"mask,omitempty" jsonschema:"本地 PNG mask，透明区域为修改范围"`
	MaskURL      string   `json:"mask_url,omitempty" jsonschema:"mask 的 HTTP(S)/data URL"`
	MaskFileID   string   `json:"mask_file_id,omitempty" jsonschema:"mask 的 File ID"`
	Markup       string   `json:"markup,omitempty" jsonschema:"本地透明 PNG 标注层"`
	MarkupURL    string   `json:"markup_url,omitempty" jsonschema:"标注层的 HTTP(S)/data URL"`
	MarkupFileID string   `json:"markup_file_id,omitempty" jsonschema:"标注层的 File ID"`
}

type mcpModelsInput struct {
	Keyword string `json:"keyword,omitempty" jsonschema:"可选的模型名关键词"`
}

func (s *mcpService) baseOptions(ctx context.Context) *options {
	return &options{
		ctx:        ctx,
		quiet:      true,
		n:          1,
		configPath: s.root.configPath,
		baseURL:    s.root.baseURL,
		timeout:    s.root.timeout,
		supplied:   map[string]bool{},
	}
}

// applyImageInput 把工具参数映射回 CLI 的 options 与 supplied 标记。
// supplied 决定可选字段是否真的发给上游，漏掉就会出现「参数没用」。
func applyImageInput(o *options, in *mcpImageInput) {
	set := func(flag string, dst *string, value string) {
		if strings.TrimSpace(value) != "" {
			*dst = value
			o.supplied[flag] = true
		}
	}
	o.prompt = in.Prompt
	set("model", &o.model, in.Model)
	set("size", &o.size, in.Size)
	set("quality", &o.quality, in.Quality)
	set("background", &o.background, in.Background)
	set("format", &o.outputFormat, in.Format)
	set("moderation", &o.moderation, in.Moderation)
	set("output-dir", &o.out, in.OutputDir)
	set("complexity", &o.complexity, in.Complexity)
	set("safety-identifier", &o.safetyIdentifier, in.SafetyIdentifier)
	set("user", &o.user, in.User)
	set("response-format", &o.responseFormat, in.ResponseFormat)
	set("style", &o.style, in.Style)
	set("input-fidelity", &o.inputFidelity, in.InputFidelity)
	set("svg-model", &o.svgModel, in.SVGModel)
	set("svg-reasoning-effort", &o.svgEffort, in.SVGReasoningEffort)
	if in.Count > 0 {
		o.n = in.Count
		o.supplied["count"] = true
	}
	if in.FrameCount > 0 {
		o.frameCount = in.FrameCount
		o.supplied["frame-count"] = true
	}
	if in.FrameDurationMS > 0 {
		o.frameDuration = in.FrameDurationMS
		o.supplied["frame-duration-ms"] = true
	}
	if in.OutputCompression != nil {
		o.outputCompression = *in.OutputCompression
		o.outputCompressionSet = true
		o.supplied["output-compression"] = true
	}
}

func (s *mcpService) generate(ctx context.Context, _ *mcp.CallToolRequest, in mcpImageInput) (*mcp.CallToolResult, mcpImageOutput, error) {
	o := s.baseOptions(ctx)
	applyImageInput(o, &in)
	return s.runImage(o, false)
}

func (s *mcpService) edit(ctx context.Context, _ *mcp.CallToolRequest, in mcpEditInput) (*mcp.CallToolResult, mcpImageOutput, error) {
	o := s.baseOptions(ctx)
	applyImageInput(o, &in.mcpImageInput)
	for _, path := range in.Images {
		o.sources = append(o.sources, imageSource{"local", path})
		o.imagePaths = append(o.imagePaths, path)
		o.supplied["image"] = true
	}
	for _, url := range in.ImageURLs {
		o.sources = append(o.sources, imageSource{"url", url})
		o.supplied["image-url"] = true
	}
	for _, id := range in.ImageFileIDs {
		o.sources = append(o.sources, imageSource{"file_id", id})
		o.supplied["image-file-id"] = true
	}
	if in.Mask != "" {
		o.maskPath = in.Mask
		o.supplied["mask"] = true
	}
	if in.MaskURL != "" {
		o.maskURL = in.MaskURL
		o.supplied["mask-url"] = true
	}
	if in.MaskFileID != "" {
		o.maskFileID = in.MaskFileID
		o.supplied["mask-file-id"] = true
	}
	if in.Markup != "" {
		o.markupPath = in.Markup
		o.supplied["markup"] = true
	}
	if in.MarkupURL != "" {
		o.markupURL = in.MarkupURL
		o.supplied["markup-url"] = true
	}
	if in.MarkupFileID != "" {
		o.markupFileID = in.MarkupFileID
		o.supplied["markup-file-id"] = true
	}
	return s.runImage(o, true)
}

func (s *mcpService) runImage(o *options, editing bool) (*mcp.CallToolResult, mcpImageOutput, error) {
	output := mcpImageOutput{Status: "failed"}
	if strings.TrimSpace(o.prompt) == "" {
		return nil, output, errors.New("prompt 不能为空")
	}
	if editing && len(o.sources) == 0 {
		return nil, output, errors.New("images / image_urls / image_file_ids 至少需要一项")
	}

	cfg, err := loadConfig(o.configPath)
	if err != nil {
		return nil, output, withExit(exitConfig, err)
	}
	if err := cmdImage(o, cfg, editing); err != nil {
		return nil, output, mcpImageError(err, o.result)
	}
	return renderMCPImageResult(o.result)
}

func mcpImageError(err error, result *imageResult) error {
	code := exitCodeOf(err)
	message := err.Error()
	meta := ""
	var failure *imageFailure
	if errors.As(err, &failure) {
		message = failure.Message
		fields := make([]string, 0, 3)
		if failure.Code != "" {
			fields = append(fields, failure.Code)
		}
		if failure.Stage != "" {
			fields = append(fields, failure.Stage)
		}
		meta = strings.Join(fields, "/")
	}
	parts := []string{fmt.Sprintf("image-gen 失败（退出码 %d）", code), message}
	if meta != "" {
		parts = append(parts, "["+meta+"]")
	}
	if result != nil && result.RequestID != nil && *result.RequestID != "" {
		parts = append(parts, "request_id="+*result.RequestID)
	}
	if hint := mcpExitHints[code]; hint != "" {
		parts = append(parts, hint)
	}
	return errors.New(strings.Join(parts, "；"))
}

var imageMIMETypes = map[string]string{
	"png":  "image/png",
	"jpeg": "image/jpeg",
	"jpg":  "image/jpeg",
	"webp": "image/webp",
	"gif":  "image/gif",
	"svg":  "image/svg+xml",
}

func renderMCPImageResult(result *imageResult) (*mcp.CallToolResult, mcpImageOutput, error) {
	if result == nil {
		return nil, mcpImageOutput{Status: "failed"}, errors.New("image-gen 没有返回结果")
	}
	output := mcpImageOutput{
		Status:    result.Status,
		Operation: result.Operation,
		Warnings:  make([]string, 0, len(result.Warnings)),
	}
	if result.Model != nil {
		output.Model = *result.Model
	}
	if result.RequestID != nil {
		output.RequestID = *result.RequestID
	}
	for _, warning := range result.Warnings {
		output.Warnings = append(output.Warnings, warning.Message)
	}

	lines := []string{}
	if len(result.Images) == 0 {
		return nil, output, errors.New("image-gen 报告成功，但没有返回任何图片")
	}
	header := fmt.Sprintf("已生成 %d 张", len(result.Images))
	if output.Model != "" {
		header += "（" + output.Model + "）"
	}
	lines = append(lines, header+"：")

	content := make([]mcp.Content, 0, len(result.Images)+1)
	for index, image := range result.Images {
		output.Images = append(output.Images, mcpImageItem{
			Path:   image.Path,
			Width:  image.Width,
			Height: image.Height,
			Bytes:  image.Bytes,
			Format: image.Format,
		})
		detail := image.Path
		if image.Width > 0 && image.Height > 0 {
			detail += fmt.Sprintf(" %dx%d", image.Width, image.Height)
		}
		if image.Bytes > 0 {
			detail += " " + humanBytes(image.Bytes)
		}
		lines = append(lines, fmt.Sprintf("%d. %s", index+1, detail))

		// 图片内容只在小图时内联，避免把大文件塞进上下文和网关日志。
		if image.Bytes > 0 && image.Bytes > mcpInlineImageLimit {
			continue
		}
		mime, ok := imageMIMETypes[strings.ToLower(image.Format)]
		if !ok {
			continue
		}
		raw, err := os.ReadFile(image.Path)
		if err != nil || len(raw) > mcpInlineImageLimit {
			continue
		}
		content = append(content, &mcp.ImageContent{Data: raw, MIMEType: mime})
	}
	for _, warning := range output.Warnings {
		lines = append(lines, "警告："+warning)
	}
	content = append([]mcp.Content{&mcp.TextContent{Text: strings.Join(lines, "\n")}}, content...)
	return &mcp.CallToolResult{Content: content}, output, nil
}

func humanBytes(n int) string {
	units := []string{"B", "KB", "MB", "GB"}
	value := float64(n)
	unit := 0
	for value >= 1024 && unit < len(units)-1 {
		value /= 1024
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", value, units[unit])
}

func (s *mcpService) models(ctx context.Context, _ *mcp.CallToolRequest, in mcpModelsInput) (*mcp.CallToolResult, mcpModelsOutput, error) {
	o := s.baseOptions(ctx)
	o.keyword = in.Keyword
	cfg, err := loadConfig(o.configPath)
	if err != nil {
		return nil, mcpModelsOutput{}, withExit(exitConfig, err)
	}
	result, err := fetchModels(o, cfg)
	if err != nil {
		return nil, mcpModelsOutput{}, mcpImageError(err, nil)
	}
	output := mcpModelsOutput(result)
	lines := []string{fmt.Sprintf("可用图像模型（%d）：", len(result.Models))}
	for _, name := range result.Models {
		lines = append(lines, "- "+name)
	}
	if !result.CapabilityDeclared {
		lines = append(lines, "注意：网关没有声明图像能力，上面的结果是从模型名推断的。")
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Join(lines, "\n")}}}, output, nil
}

func (s *mcpService) runHTTP(ctx context.Context) error {
	token := strings.TrimSpace(s.root.mcpToken)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("IMAGE_GEN_SERVICE_TOKEN"))
	}
	if token == "" {
		fmt.Fprintln(os.Stderr, "image-gen: 警告：未设置 --service-token / IMAGE_GEN_SERVICE_TOKEN，HTTP MCP 不校验调用方")
	}

	server := s.server()
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		MaxRequestBodyBytes: mcpMaxRequestBody,
	})

	mux := http.NewServeMux()
	mux.Handle(s.root.mcpPath, bearerAuth(token, handler))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})

	srv := &http.Server{
		Addr:              s.root.mcpAddr,
		Handler:           mux,
		ReadHeaderTimeout: mcpReadHeaderTimeout,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe()
	}()
	fmt.Fprintf(os.Stderr, "image-gen: MCP HTTP server listening on %s%s\n", s.root.mcpAddr, s.root.mcpPath)

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// bearerAuth 对 HTTP MCP 做 Bearer 校验；token 为空时直接放行（仅建议本机使用）。
func bearerAuth(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	expected := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		supplied := []byte(strings.TrimSpace(r.Header.Get("Authorization")))
		if len(supplied) != len(expected) || subtle.ConstantTimeCompare(supplied, expected) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
