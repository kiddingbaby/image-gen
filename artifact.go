package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	artifactSchemaVersion = 1
	artifactIDHexLen      = 16
	auditPromptExcerpt    = 200 // 审计里保留的提示词字符数上限
	auditSchemaVersion    = 1

	defaultAuditMaxBytes int64 = 64 << 20 // audit.jsonl 单文件上限，超出后轮转
)

var artifactIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

// artifactInfo 是一次落盘产物的稳定引用；id 由内容哈希派生，重复内容不会重复落盘。
type artifactInfo struct {
	ID     string `json:"artifact_id"`
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
	Format string `json:"format"`
}

// auditError 只记录判断恢复策略需要的字段，不复制完整上游响应。
type auditError struct {
	ExitCode          int      `json:"exit_code"`
	Code              string   `json:"code,omitempty"`
	Stage             string   `json:"stage,omitempty"`
	GenerationStatus  string   `json:"generation_status,omitempty"`
	RetryScope        string   `json:"retry_scope,omitempty"`
	RetryAfterSeconds *float64 `json:"retry_after_seconds,omitempty"`
	Message           string   `json:"message,omitempty"`
}

// auditRecord 是 audit.jsonl 的一行；字段只增不改，后续按 schema_version 演进。
type auditRecord struct {
	SchemaVersion int            `json:"schema_version"`
	Time          string         `json:"time"`
	Tool          string         `json:"tool"`
	Status        string         `json:"status"`
	Model         string         `json:"model,omitempty"`
	RequestID     string         `json:"request_id,omitempty"`
	PromptSHA256  string         `json:"prompt_sha256"`
	PromptExcerpt string         `json:"prompt_excerpt,omitempty"`
	PromptChars   int            `json:"prompt_chars,omitempty"`
	DurationMS    int64          `json:"duration_ms"`
	Images        []mcpImageItem `json:"images,omitempty"`
	Warnings      []string       `json:"warnings,omitempty"`
	Error         *auditError    `json:"error,omitempty"`
}

// artifactStore 管理服务端产物与审计日志。同进程内并发调用由 mu 串行化。
type artifactStore struct {
	dir           string
	auditPath     string
	auditMaxBytes int64
	auditBytes    int64
	retention     time.Duration
	mu            sync.Mutex
	audit         *os.File
}

func defaultMCPStateDir() string {
	if dir := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); dir != "" {
		return filepath.Join(dir, "image-gen")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "state", "image-gen")
}

func newArtifactStore(stateDir string, retentionDays int, auditMaxBytes int64) (*artifactStore, error) {
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return nil, errors.New("产物状态目录为空；用 --state-dir 指定，或设置 XDG_STATE_HOME")
	}
	dir := filepath.Join(stateDir, "artifacts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建产物目录失败：%w", err)
	}
	auditPath := filepath.Join(stateDir, "audit.jsonl")
	audit, err := os.OpenFile(auditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开审计日志失败：%w", err)
	}
	var auditBytes int64
	if info, statErr := audit.Stat(); statErr == nil {
		auditBytes = info.Size()
	}
	retention := time.Duration(0)
	if retentionDays > 0 {
		retention = time.Duration(retentionDays) * 24 * time.Hour
	}
	return &artifactStore{
		dir:           dir,
		auditPath:     auditPath,
		auditMaxBytes: auditMaxBytes,
		auditBytes:    auditBytes,
		retention:     retention,
		audit:         audit,
	}, nil
}

func (s *artifactStore) Close() error {
	if s == nil || s.audit == nil {
		return nil
	}
	return s.audit.Close()
}

func artifactExtension(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "jpeg", "jpg":
		return "jpg"
	case "png", "webp", "gif", "svg":
		return strings.ToLower(strings.TrimSpace(format))
	default:
		return "bin"
	}
}

// Save 按内容哈希落盘；已存在同名同大小文件时直接复用，避免重复写。
func (s *artifactStore) Save(data []byte, format string) (artifactInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sum := sha256.Sum256(data)
	full := hex.EncodeToString(sum[:])
	id := full[:artifactIDHexLen]
	path := filepath.Join(s.dir, id+"."+artifactExtension(format))
	if info, err := os.Stat(path); err == nil && info.Size() == int64(len(data)) {
		return artifactInfo{ID: id, Path: path, SHA256: full, Bytes: len(data), Format: format}, nil
	}

	tmp, err := os.CreateTemp(s.dir, ".tmp-"+id+"-*")
	if err != nil {
		return artifactInfo{}, fmt.Errorf("创建产物临时文件失败：%w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return artifactInfo{}, fmt.Errorf("写入产物失败：%w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return artifactInfo{}, fmt.Errorf("关闭产物文件失败：%w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		cleanup()
		return artifactInfo{}, fmt.Errorf("设置产物权限失败：%w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return artifactInfo{}, fmt.Errorf("保存产物失败：%w", err)
	}
	return artifactInfo{ID: id, Path: path, SHA256: full, Bytes: len(data), Format: format}, nil
}

// Resolve 把 artifact_id 解析回本地路径，供编辑复用已留存产物。
func (s *artifactStore) Resolve(id string) (string, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if !artifactIDPattern.MatchString(id) {
		return "", fmt.Errorf("artifact id 格式无效：%q", id)
	}
	matches, err := filepath.Glob(filepath.Join(s.dir, id+".*"))
	if err != nil {
		return "", fmt.Errorf("查找产物失败：%w", err)
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("artifact %s 不存在或已超过保留期", id)
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("artifact %s 对应多个文件，拒绝继续", id)
	}
	return matches[0], nil
}

// Cleanup 删除超过保留期的产物并返回删除数量；retention <= 0 时不做任何事。
func (s *artifactStore) Cleanup(now time.Time) (int, error) {
	if s == nil || s.retention <= 0 {
		return 0, nil
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, fmt.Errorf("读取产物目录失败：%w", err)
	}
	cutoff := now.Add(-s.retention)
	removed := 0
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".tmp-") {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, entry.Name())); err == nil {
			removed++
		}
	}
	return removed, nil
}

// Audit 追加一行 JSON 审计记录；超过 auditMaxBytes 时先轮转为 audit.jsonl.1。
// 轮转失败会停用后续轮转并返回错误，但当前记录仍会写入，避免静默丢审计。
func (s *artifactStore) Audit(record auditRecord) error {
	if s == nil || s.audit == nil {
		return errors.New("审计日志不可用")
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	line := append(data, '\n')

	s.mu.Lock()
	defer s.mu.Unlock()
	var rotateErr error
	if s.auditMaxBytes > 0 && s.auditBytes+int64(len(line)) > s.auditMaxBytes {
		rotateErr = s.rotateAuditLocked()
	}
	if s.audit == nil {
		if rotateErr != nil {
			return rotateErr
		}
		return errors.New("审计日志不可用")
	}
	written, err := s.audit.Write(line)
	s.auditBytes += int64(written)
	return errors.Join(rotateErr, err)
}

// rotateAuditLocked 把当前审计文件改名为 .1 并重新打开；旧的 .1 会被覆盖。
// 任何一步失败都会尝试重新打开原文件继续追加，并停用轮转，避免后续记录被丢弃。
// 调用方必须持有 s.mu。
func (s *artifactStore) rotateAuditLocked() error {
	if s.audit == nil {
		return errors.New("审计日志不可用")
	}
	if err := s.audit.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		s.auditMaxBytes = 0
		if reopenErr := s.reopenAuditLocked(); reopenErr != nil {
			return fmt.Errorf("关闭审计日志失败：%w；重新打开也失败：%w", err, reopenErr)
		}
		return fmt.Errorf("关闭审计日志失败：%w", err)
	}
	_ = os.Remove(s.auditPath + ".1")
	if err := os.Rename(s.auditPath, s.auditPath+".1"); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.auditMaxBytes = 0
		if reopenErr := s.reopenAuditLocked(); reopenErr != nil {
			return fmt.Errorf("轮转审计日志失败：%w；重新打开也失败：%w", err, reopenErr)
		}
		return fmt.Errorf("轮转审计日志失败：%w", err)
	}
	audit, err := os.OpenFile(s.auditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		s.audit = nil
		return fmt.Errorf("重新打开审计日志失败：%w", err)
	}
	s.audit = audit
	s.auditBytes = 0
	return nil
}

// reopenAuditLocked 在原路径重新打开审计日志；调用方必须持有 s.mu。
func (s *artifactStore) reopenAuditLocked() error {
	audit, err := os.OpenFile(s.auditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		s.audit = nil
		return err
	}
	s.audit = audit
	if info, statErr := audit.Stat(); statErr == nil {
		s.auditBytes = info.Size()
	}
	return nil
}

func promptSHA256(prompt string) string {
	sum := sha256.Sum256([]byte(prompt))
	return hex.EncodeToString(sum[:])
}

func promptChars(prompt string) int {
	return utf8.RuneCountInString(strings.TrimSpace(prompt))
}

func promptExcerpt(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if utf8.RuneCountInString(prompt) <= auditPromptExcerpt {
		return prompt
	}
	runes := []rune(prompt)
	return string(runes[:auditPromptExcerpt]) + "…"
}
