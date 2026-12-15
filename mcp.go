package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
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
	mcpDefaultRetention  = 30 // 产物保留天数；0 表示不清理
	mcpCleanupInterval   = time.Hour
	mcpSessionTimeout    = 30 * time.Minute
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
	cmd.Flags().StringVar(&o.mcpStateDir, "state-dir", defaultMCPStateDir(), "产物与审计日志的保存目录")
	cmd.Flags().IntVar(&o.mcpRetentionDays, "retention-days", mcpDefaultRetention, "产物保留天数，0 表示不清理")
	cmd.Flags().BoolVar(&o.mcpNoStore, "no-store", false, "不保存产物、不写审计日志（仅调试用）")
	cmd.Flags().Int64Var(&o.mcpAuditMaxBytes, "audit-max-bytes", defaultAuditMaxBytes, "audit.jsonl 轮转阈值，0 表示不轮转")
	cmd.Flags().BoolVar(&o.mcpAllowUnauth, "allow-unauthenticated", false, "HTTP 模式允许无 token 启动（仅本机调试）")
	return cmd
}

const mcpLong = `把生成、编辑和模型列表暴露成 MCP 工具。

stdio（默认）供客户端作为子进程拉起：
  image-gen mcp

streamable HTTP 供远程客户端或网关连接；必须设置 --service-token 或
IMAGE_GEN_SERVICE_TOKEN，否则拒绝启动（仅本机调试可加 --allow-unauthenticated）：
  image-gen mcp --transport http --addr 127.0.0.1:8090 --path /mcp

工具直接复用 CLI 的配置解析、请求和落盘逻辑，配置文件与环境变量与 CLI 相同。
产物默认保存在 --state-dir（默认 $XDG_STATE_HOME/image-gen 或 ~/.local/state/image-gen）：
artifacts/ 下按内容哈希落盘，audit.jsonl 记录每次调用；--retention-days 控制产物清理。
返回的 artifact_id 可直接用于 edit_image 的 artifact_ids，不需要重新上传。`

const mcpExamples = `  image-gen mcp
  image-gen mcp --transport http --addr 127.0.0.1:8090
  IMAGE_GEN_SERVICE_TOKEN=secret image-gen mcp --transport http
  image-gen mcp --state-dir ~/.local/state/image-gen --retention-days 30 --audit-max-bytes 67108864`

func cmdMCP(o *options) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	service := &mcpService{root: o}
	if !o.mcpNoStore {
		stateDir := strings.TrimSpace(o.mcpStateDir)
		if stateDir == "" {
			stateDir = defaultMCPStateDir()
		}
		store, err := newArtifactStore(stateDir, o.mcpRetentionDays, o.mcpAuditMaxBytes)
		if err != nil {
			return withExit(exitConfig, err)
		}
		service.store = store
		defer func() { _ = store.Close() }()
		if removed, err := store.Cleanup(time.Now()); err != nil {
			warnf("清理过期产物失败：%v", err)
		} else if removed > 0 {
			fmt.Fprintf(os.Stderr, "image-gen: 清理过期产物 %d 个\n", removed)
		}
	}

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
	root  *options
	store *artifactStore
}

func (s *mcpService) server() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "image-gen",
		Version: effectiveVersion(),
	}, nil)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "generate_image",
		Description: "通过兼容 OpenAI Images API 的网关生成图片并留存。" +
			"返回 artifact_id、sha256 和稳定的绝对路径；小图会同时作为 image content 返回。",
	}, s.generate)

	mcp.AddTool(srv, &mcp.Tool{
		Name: "edit_image",
		Description: "编辑本地图片、已留存产物或引用图，另存新文件并返回 artifact_id 与路径。" +
			"引用顺序：images → artifact_ids → image_urls → image_file_ids。",
	}, s.edit)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_models",
		Description: "列出网关可用的图像模型，可按关键词过滤。",
	}, s.models)

	return srv
}

type mcpImageItem struct {
	Path       string `json:"path"`
	ArtifactID string `json:"artifact_id,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	OutputPath string `json:"output_path,omitempty"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	Bytes      int    `json:"bytes,omitempty"`
	Format     string `json:"format,omitempty"`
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
	ArtifactIDs  []string `json:"artifact_ids,omitempty" jsonschema:"已留存的 artifact_id，用于修改之前生成的图"`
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
		stdout:     io.Discard, // stdio 传输下 stdout 只能是 JSON-RPC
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
	return s.runImage(o, false, "generate_image")
}

func (s *mcpService) edit(ctx context.Context, _ *mcp.CallToolRequest, in mcpEditInput) (*mcp.CallToolResult, mcpImageOutput, error) {
	o := s.baseOptions(ctx)
	applyImageInput(o, &in.mcpImageInput)
	for _, path := range in.Images {
		o.sources = append(o.sources, imageSource{"local", path})
		o.imagePaths = append(o.imagePaths, path)
		o.supplied["image"] = true
	}
	for _, id := range in.ArtifactIDs {
		if s.store == nil {
			return nil, mcpImageOutput{Status: "failed"}, errors.New("未启用产物存储（--no-store），artifact_ids 不可用")
		}
		path, resolveErr := s.store.Resolve(id)
		if resolveErr != nil {
			return nil, mcpImageOutput{Status: "failed"}, resolveErr
		}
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
	return s.runImage(o, true, "edit_image")
}

type storedArtifact struct {
	info         artifactInfo
	originalPath string
	ok           bool
}

func (s *mcpService) runImage(o *options, editing bool, tool string) (*mcp.CallToolResult, mcpImageOutput, error) {
	start := time.Now()
	output := mcpImageOutput{Status: "failed"}

	if strings.TrimSpace(o.prompt) == "" {
		err := withExit(exitUsage, errors.New("prompt 不能为空"))
		s.recordImageAudit(tool, o, start, nil, err, nil)
		return nil, output, err
	}
	if strings.TrimSpace(o.prompt) == "-" {
		err := withExit(exitUsage, errors.New(`prompt 不能是单个 "-"：MCP 不支持从 stdin 读取提示词`))
		s.recordImageAudit(tool, o, start, nil, err, nil)
		return nil, output, err
	}
	if editing && len(o.sources) == 0 {
		err := withExit(exitUsage, errors.New("images / artifact_ids / image_urls / image_file_ids 至少需要一项"))
		s.recordImageAudit(tool, o, start, nil, err, nil)
		return nil, output, err
	}

	explicitOutputDir := o.supplied["output-dir"]

	// 服务模式下每次调用使用临时输出目录；产物留存后删除临时文件，
	// 避免长期运行的服务在 cwd 里堆文件。
	tempDir := ""
	if s.store != nil && strings.TrimSpace(o.out) == "" {
		dir, err := os.MkdirTemp("", "image-gen-mcp-")
		if err != nil {
			werr := withExit(exitGeneral, fmt.Errorf("创建临时输出目录失败：%w", err))
			s.recordImageAudit(tool, o, start, nil, werr, nil)
			return nil, output, werr
		}
		tempDir = dir
		o.out = dir
	}
	keepTempDir := false
	if tempDir != "" {
		defer func() {
			if !keepTempDir {
				_ = os.RemoveAll(tempDir)
			}
		}()
	}

	cfg, err := loadConfig(o.configPath)
	if err != nil {
		werr := withExit(exitConfig, err)
		s.recordImageAudit(tool, o, start, nil, werr, nil)
		return nil, output, werr
	}
	if err := cmdImage(o, cfg, editing); err != nil {
		s.recordImageAudit(tool, o, start, nil, err, o.result)
		return nil, output, mcpImageError(err, o.result)
	}

	stored := make([]storedArtifact, len(o.result.Images))
	if s.store != nil {
		var persistErr error
		for i := range o.result.Images {
			image := &o.result.Images[i]
			raw, readErr := os.ReadFile(image.Path)
			if readErr != nil {
				persistErr = fmt.Errorf("读取产物 %s 失败：%w", image.Path, readErr)
				continue
			}
			info, saveErr := s.store.Save(raw, image.Format)
			if saveErr != nil {
				persistErr = fmt.Errorf("留存产物失败：%w", saveErr)
				continue
			}
			originalPath := ""
			if explicitOutputDir {
				originalPath = image.Path
			}
			stored[i] = storedArtifact{info: info, originalPath: originalPath, ok: true}
			image.Path = info.Path
			image.Bytes = info.Bytes
		}
		if persistErr != nil {
			// 保留已生成文件，避免失败时把付费产物也删掉。
			keepTempDir = true
			location := o.out
			if location == "" {
				location = tempDir
			}
			werr := withExit(exitGeneral, fmt.Errorf("%w；已生成文件保留在 %s", persistErr, location))
			s.recordImageAudit(tool, o, start, nil, werr, o.result)
			return nil, output, werr
		}
	}

	result, rendered, renderErr := renderMCPImageResult(o.result, stored)
	if renderErr != nil {
		s.recordImageAudit(tool, o, start, &rendered, renderErr, o.result)
		return nil, rendered, renderErr
	}
	s.recordImageAudit(tool, o, start, &rendered, nil, o.result)
	return result, rendered, nil
}

// recordImageAudit 把一次工具调用写入 audit.jsonl；失败只告警，不影响调用结果。
func (s *mcpService) recordImageAudit(tool string, o *options, start time.Time, output *mcpImageOutput, callErr error, result *imageResult) {
	if s == nil || s.store == nil {
		return
	}
	record := auditRecord{
		SchemaVersion: auditSchemaVersion,
		Time:          time.Now().Format(time.RFC3339),
		Tool:          tool,
		Status:        "succeeded",
		PromptSHA256:  promptSHA256(o.prompt),
		PromptExcerpt: promptExcerpt(o.prompt),
		PromptChars:   promptChars(o.prompt),
		DurationMS:    time.Since(start).Milliseconds(),
	}
	if output != nil {
		record.Status = output.Status
		record.Model = output.Model
		record.RequestID = output.RequestID
		record.Images = output.Images
		record.Warnings = output.Warnings
	}
	if result != nil && result.RequestID != nil && record.RequestID == "" {
		record.RequestID = *result.RequestID
	}
	if callErr != nil {
		record.Status = "failed"
		auditErr := &auditError{ExitCode: exitCodeOf(callErr), Message: truncate(callErr.Error(), 500)}
		var failure *imageFailure
		if errors.As(callErr, &failure) {
			auditErr.Code = failure.Code
			auditErr.Stage = failure.Stage
			auditErr.GenerationStatus = failure.GenerationStatus
			auditErr.RetryScope = failure.Retry.Scope
			auditErr.RetryAfterSeconds = failure.Retry.AfterSeconds
			auditErr.Message = truncate(failure.Message, 500)
			if auditErr.GenerationStatus == "" && result != nil {
				auditErr.GenerationStatus = result.generationStatus
			}
			if record.RequestID == "" && failure.RequestID != nil {
				record.RequestID = *failure.RequestID
			}
		}
		record.Error = auditErr
	}
	if err := s.store.Audit(record); err != nil {
		warnf("写审计日志失败：%v", err)
	}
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
	if failure != nil {
		generationStatus := failure.GenerationStatus
		if generationStatus == "" && result != nil {
			generationStatus = result.generationStatus
		}
		if generationStatus != "" && generationStatus != "not_started" {
			parts = append(parts, "generation_status="+generationStatus)
		}
		if failure.Retry.Scope != "" && failure.Retry.Scope != "none" {
			retry := "retry=" + failure.Retry.Scope
			if failure.Retry.AfterSeconds != nil {
				retry += fmt.Sprintf("(after %.1fs)", *failure.Retry.AfterSeconds)
			}
			parts = append(parts, retry)
		}
		if failure.HTTPStatus != nil {
			parts = append(parts, fmt.Sprintf("http_status=%d", *failure.HTTPStatus))
		}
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

func renderMCPImageResult(result *imageResult, stored []storedArtifact) (*mcp.CallToolResult, mcpImageOutput, error) {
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
		item := mcpImageItem{
			Path:   image.Path,
			Width:  image.Width,
			Height: image.Height,
			Bytes:  image.Bytes,
			Format: image.Format,
		}
		if index < len(stored) && stored[index].ok {
			item.ArtifactID = stored[index].info.ID
			item.SHA256 = stored[index].info.SHA256
			if stored[index].originalPath != "" && stored[index].originalPath != image.Path {
				item.OutputPath = stored[index].originalPath
			}
		}
		output.Images = append(output.Images, item)
		detail := image.Path
		if image.Width > 0 && image.Height > 0 {
			detail += fmt.Sprintf(" %dx%d", image.Width, image.Height)
		}
		if image.Bytes > 0 {
			detail += " " + humanBytes(image.Bytes)
		}
		if item.ArtifactID != "" {
			detail += " artifact=" + item.ArtifactID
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

// httpHandler 组装 MCP 路由：/mcp 需要 Bearer，/health 与 /healthz 公开给探针。
func (s *mcpService) httpHandler(token string) http.Handler {
	server := s.server()
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		MaxRequestBodyBytes: mcpMaxRequestBody,
		SessionTimeout:      mcpSessionTimeout,
	})

	path := strings.TrimSpace(s.root.mcpPath)
	if path == "" {
		path = mcpDefaultPath
	}
	mux := http.NewServeMux()
	mux.Handle(path, bearerAuth(token, handler))
	health := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	}
	mux.HandleFunc("/health", health)
	mux.HandleFunc("/healthz", health)
	return mux
}

func (s *mcpService) httpServiceToken() string {
	if token := strings.TrimSpace(s.root.mcpToken); token != "" {
		return token
	}
	return strings.TrimSpace(os.Getenv("IMAGE_GEN_SERVICE_TOKEN"))
}

// resolveHTTPToken 决定 HTTP 模式是否允许启动：缺 token 且未显式放开时拒绝。
func (s *mcpService) resolveHTTPToken() (string, error) {
	token := s.httpServiceToken()
	if token == "" && !s.root.mcpAllowUnauth {
		return "", withExit(exitConfig, errors.New(
			"HTTP MCP 需要 --service-token 或 IMAGE_GEN_SERVICE_TOKEN；仅本机调试可加 --allow-unauthenticated"))
	}
	return token, nil
}

func (s *mcpService) runHTTP(ctx context.Context) error {
	token, err := s.resolveHTTPToken()
	if err != nil {
		return err
	}
	if token == "" {
		fmt.Fprintln(os.Stderr, "image-gen: 警告：HTTP MCP 未校验调用方（--allow-unauthenticated），仅建议本机调试使用")
	}
	if s.store != nil {
		go s.cleanupLoop(ctx)
	}

	srv := &http.Server{
		Addr:              s.root.mcpAddr,
		Handler:           s.httpHandler(token),
		ReadHeaderTimeout: mcpReadHeaderTimeout,
		IdleTimeout:       2 * time.Minute,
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

// cleanupLoop 定期清理过期产物；审计日志不参与清理。
func (s *mcpService) cleanupLoop(ctx context.Context) {
	if s.store == nil || s.store.retention <= 0 {
		return
	}
	ticker := time.NewTicker(mcpCleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			removed, err := s.store.Cleanup(time.Now())
			if err != nil {
				warnf("清理过期产物失败：%v", err)
			} else if removed > 0 {
				fmt.Fprintf(os.Stderr, "image-gen: 清理过期产物 %d 个\n", removed)
			}
		}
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
