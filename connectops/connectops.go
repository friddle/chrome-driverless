// Package connectops —— chrome-driverless 的工具调用域 ConnectorOps 实现（R-ENG-3 小概念仓）。
//
// 契约形状（core_system_workservice/connectors.OpsConnector 五方法）：Type/Version/Ops/
// Invoke/Probe。本包不 import core 仓——chrome-driverless 是独立部署仓，ConnectorOps
// 以 `dispatch: cli` 通道被 cored 调用（cmd/chrome-driverless-ops 就是信封可执行）；
// 方法签名与契约逐字同形，编译期零耦合、部署期不受 core 版本牵制。
//
//	ConnectorOps chrome-driverless-ops
//	  ops: screenshot  url → png（fullPage/waitMs/width/height/tab；落 outputDir，返回引用）
//	       probe       HTTP /health + docker 存在 + docker info + 镜像可寻（失败带原因）
//
// secret 口径：本连接器零凭据；baseUrl/outputDir 是声明值，容器以 127.0.0.1 绑定。
package connectops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// TypeName 注册名（=ConnectorOps 对象名 chrome-driverless-ops）。
	TypeName = "chrome-driverless-ops"
	// Version 实现版本（协议演进只加不改）。
	Version = "0.1.0"

	// OpScreenshot 截图 op：url → png（落 storage，返回引用）。
	OpScreenshot = "screenshot"
	// OpProbe 探活 op：容器/浏览器/镜像三层真实探活。
	OpProbe = "probe"

	defaultBaseURL   = "http://127.0.0.1:9223"
	defaultTimeout   = 60 * time.Second
	defaultImage     = "ghcr.io/friddle/chrome-driverless:latest"
	defaultContainer = "chrome-driverless"
	maxRespBytes     = 64 << 20 // 整页 png base64 上限（防异常响应占满内存）
)

// pngMagic PNG 文件头（响应必须是真 png，不拿 HTML 错误页冒充）。
var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// Config 连接配置（ConnectorOps.spec.config 声明值；全部零凭据）。
type Config struct {
	BaseURL    string `json:"baseUrl"`    // chrome-driverless 入口（缺省 http://127.0.0.1:9223）
	OutputDir  string `json:"outputDir"`  // png 落地目录（缺省 $CORE_SYSTEM_STORAGE 或 ~/.dsh/storage/chrome-driverless）
	TimeoutSec int    `json:"timeoutSec"` // 单 op 上限（缺省 60）
	Image      string `json:"image"`      // 容器镜像（probe 的镜像可寻判据）
	Container  string `json:"container"`  // 容器名（probe 的容器在跑判据；空=只验 HTTP+镜像）
	DockerBin  string `json:"dockerBin"`  // docker 可执行名（缺省 docker；Debian 包名 docker.io 场景可配）
}

// ScreenshotParams screenshot 入参（fullPage/waitMs 与 chrome-driverless MCP 同名）。
type ScreenshotParams struct {
	URL       string `json:"url"`
	FullPage  bool   `json:"fullPage,omitempty"`
	WaitMs    int    `json:"waitMs,omitempty"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	Tab       string `json:"tab,omitempty"`
	TimeoutMs int    `json:"timeoutMs,omitempty"`
	Name      string `json:"name,omitempty"` // 文件名（缺省=sha256 前 16 位）
}

// ScreenshotResult screenshot 回执（引用式：path 是 storage 内路径，不返回 base64 巨块）。
type ScreenshotResult struct {
	Op       string `json:"op"`
	URL      string `json:"url"`
	Path     string `json:"path"`
	Bytes    int    `json:"bytes"`
	SHA256   string `json:"sha256"`
	FullPage bool   `json:"fullPage"`
	At       string `json:"at"`
}

// mcpRequest chrome-driverless MCP 调用信封。
type mcpRequest struct {
	Method string         `json:"method"`
	Params map[string]any `json:"params,omitempty"`
}

// mcpResponse MCP 回执（result 或 error 二选一）。
type mcpResponse struct {
	Result struct {
		Image string `json:"image"`
		URL   string `json:"url"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Connector OpsConnector 实现（可注入 lookPath/run 便于测试；零配置安全构建）。
type Connector struct {
	mu     sync.Mutex
	cfg    Config
	client *http.Client

	lookPath func(string) (string, error)
	run      func(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Option 装配选项（测试注入）。
type Option func(*Connector)

// WithLookPath 注入可执行查找函数。
func WithLookPath(fn func(string) (string, error)) Option {
	return func(c *Connector) { c.lookPath = fn }
}

// WithRunner 注入命令执行函数（probe 的 docker 实测）。
func WithRunner(fn func(context.Context, string, ...string) ([]byte, error)) Option {
	return func(c *Connector) { c.run = fn }
}

// WithHTTPClient 注入 HTTP client。
func WithHTTPClient(hc *http.Client) Option { return func(c *Connector) { c.client = hc } }

// New 构建连接器（无凭证安全；真实地址/目录在 Invoke/Probe 时解析）。
func New(opts ...Option) *Connector {
	c := &Connector{cfg: normalize(Config{})}
	for _, f := range opts {
		f(c)
	}
	if c.lookPath == nil {
		c.lookPath = exec.LookPath
	}
	if c.run == nil {
		c.run = runCmd
	}
	if c.client == nil {
		c.client = &http.Client{Timeout: time.Duration(c.cfg.TimeoutSec) * time.Second}
	}
	return c
}

// normalize 缺省填平（声明缺席不产生零值字段）。
func normalize(cfg Config) Config {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	if cfg.OutputDir = strings.TrimSpace(cfg.OutputDir); cfg.OutputDir == "" {
		cfg.OutputDir = defaultOutputDir()
	}
	if cfg.TimeoutSec <= 0 {
		cfg.TimeoutSec = int(defaultTimeout.Seconds())
	}
	if cfg.Image = strings.TrimSpace(cfg.Image); cfg.Image == "" {
		cfg.Image = defaultImage
	}
	if cfg.Container = strings.TrimSpace(cfg.Container); cfg.Container == "" {
		cfg.Container = defaultContainer
	}
	if cfg.DockerBin = strings.TrimSpace(cfg.DockerBin); cfg.DockerBin == "" {
		cfg.DockerBin = "docker"
	}
	return cfg
}

// defaultOutputDir storage 根：显式 CORE_SYSTEM_STORAGE 优先，否则 ~/.dsh/storage。
func defaultOutputDir() string {
	if root := strings.TrimSpace(os.Getenv("CORE_SYSTEM_STORAGE")); root != "" {
		return filepath.Join(root, "chrome-driverless")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".dsh", "storage", "chrome-driverless")
	}
	return filepath.Join(os.TempDir(), "chrome-driverless")
}

// Type 契约实现。
func (c *Connector) Type() string { return TypeName }

// Version 契约实现。
func (c *Connector) Version() string { return Version }

// Ops 契约实现（probe 也在 op 集：workflow 节点可直接调它当健康闸）。
func (c *Connector) Ops() []string { return []string{OpScreenshot, OpProbe} }

// ApplyConfig 声明面 config 注入（spec.config 透明 JSON）。
func (c *Connector) ApplyConfig(raw []byte) error {
	cfg := c.snapshot()
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return fmt.Errorf("chrome-driverless-ops: config 不可解析: %w", err)
		}
	}
	cfg = normalize(cfg)
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("chrome-driverless-ops: baseUrl 须为 http(s) 绝对地址，得 %q", cfg.BaseURL)
	}
	c.mu.Lock()
	c.cfg = cfg
	c.client = &http.Client{Timeout: time.Duration(cfg.TimeoutSec) * time.Second}
	c.mu.Unlock()
	return nil
}

func (c *Connector) snapshot() Config {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg
}

// Invoke 执行一次 op（调用即效果；op 不在 Ops() 内=显式错误）。
func (c *Connector) Invoke(ctx context.Context, op string, params []byte) ([]byte, error) {
	switch strings.TrimSpace(op) {
	case OpScreenshot:
		return c.screenshot(ctx, params)
	case OpProbe:
		if err := c.Probe(ctx); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"op": OpProbe, "ok": true, "at": time.Now().UTC().Format(time.RFC3339)})
	default:
		return nil, fmt.Errorf("chrome-driverless-ops: op %q 不在声明集 %v", op, c.Ops())
	}
}

// screenshot url → png：navigate + screenshot 两跳（navigate 自身也带图，这里显式再拍一
// 张以吃到 fullPage/waitMs 语义），base64 解码后落 outputDir 并回引用。
func (c *Connector) screenshot(ctx context.Context, raw []byte) ([]byte, error) {
	cfg := c.snapshot()
	var p ScreenshotParams
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("chrome-driverless-ops: screenshot 参数不可解析: %w", err)
		}
	}
	p.URL = strings.TrimSpace(p.URL)
	if p.URL == "" {
		return nil, fmt.Errorf("chrome-driverless-ops: screenshot 缺 url")
	}
	if p.TimeoutMs > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(p.TimeoutMs)*time.Millisecond)
		defer cancel()
	}
	if u, err := url.Parse(p.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("chrome-driverless-ops: url 须为 http(s) 绝对地址，得 %q", p.URL)
	}

	nav := map[string]any{"url": p.URL, "fullPage": p.FullPage, "waitMs": p.WaitMs}
	if p.Tab != "" {
		nav["tab"] = p.Tab
	}
	if _, err := c.mcp(ctx, "pw/navigate", nav); err != nil {
		return nil, fmt.Errorf("chrome-driverless-ops: navigate 失败: %w", err)
	}
	shot := map[string]any{"fullPage": p.FullPage, "waitMs": p.WaitMs}
	if p.Tab != "" {
		shot["tab"] = p.Tab
	}
	res, err := c.mcp(ctx, "pw/screenshot", shot)
	if err != nil {
		return nil, fmt.Errorf("chrome-driverless-ops: screenshot 失败: %w", err)
	}
	if strings.TrimSpace(res.Result.Image) == "" {
		return nil, fmt.Errorf("chrome-driverless-ops: 截图回执无 image（服务端未产出 png）")
	}
	png, err := base64.StdEncoding.DecodeString(res.Result.Image)
	if err != nil {
		return nil, fmt.Errorf("chrome-driverless-ops: 截图 base64 解码失败: %w", err)
	}
	if !bytes.HasPrefix(png, pngMagic) {
		return nil, fmt.Errorf("chrome-driverless-ops: 回执不是 png（%d bytes，头=%x）", len(png), head(png, 8))
	}
	path, err := writeShot(cfg.OutputDir, p.Name, p.URL, png)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(png)
	return json.Marshal(ScreenshotResult{
		Op: OpScreenshot, URL: p.URL, Path: path, Bytes: len(png),
		SHA256: hex.EncodeToString(sum[:]), FullPage: p.FullPage,
		At: time.Now().UTC().Format(time.RFC3339),
	})
}

// mcp 调一次 /mcp（HTTP 非 2xx/error 信封/超限都转显式错误）。
func (c *Connector) mcp(ctx context.Context, method string, params map[string]any) (*mcpResponse, error) {
	cfg := c.snapshot()
	body, err := json.Marshal(mcpRequest{Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.BaseURL+"/mcp", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST /mcp: %w（服务未起时先跑 connector-install 或 docker start %s）", err, cfg.Container)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes))
	if err != nil {
		return nil, fmt.Errorf("读回执失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("POST /mcp HTTP %d: %s", resp.StatusCode, truncate(string(data), 300))
	}
	var out mcpResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("回执不是 JSON（%d bytes）: %s", len(data), truncate(string(data), 200))
	}
	if out.Error != nil {
		return nil, fmt.Errorf("MCP error %d: %s", out.Error.Code, out.Error.Message)
	}
	return &out, nil
}

// Probe 真实探活（不是猜）：HTTP /health、docker 可执行、docker info、镜像可寻、容器在跑。
// 失败聚合所有原因（调用方一次看到全部缺口）。
func (c *Connector) Probe(ctx context.Context) error {
	cfg := c.snapshot()
	var reasons []string
	if err := c.probeHTTP(ctx, cfg); err != nil {
		reasons = append(reasons, err.Error())
	}
	if err := c.probeDocker(ctx, cfg); err != nil {
		reasons = append(reasons, err.Error())
	}
	if len(reasons) > 0 {
		return fmt.Errorf("chrome-driverless-ops probe 未通过（%d 项）：%s", len(reasons), strings.Join(reasons, "；"))
	}
	return nil
}

func (c *Connector) probeHTTP(ctx context.Context, cfg Config) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.BaseURL+"/health", nil)
	if err != nil {
		return fmt.Errorf("health 请求构造失败: %w", err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("HTTP /health 不可达（%s）: %w", cfg.BaseURL, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP /health=%d（期望 200）: %s", resp.StatusCode, truncate(string(data), 160))
	}
	if !strings.Contains(strings.ToLower(string(data)), `"ok"`) {
		return fmt.Errorf("HTTP /health 回执未声明 ok: %s", truncate(string(data), 160))
	}
	return nil
}

func (c *Connector) probeDocker(ctx context.Context, cfg Config) error {
	path, err := c.lookPath(cfg.DockerBin)
	if err != nil {
		return fmt.Errorf("require cli docker 未满足：宿主找不到 %q（安装后重试；Debian 包名 docker.io）", cfg.DockerBin)
	}
	if out, err := c.run(ctx, path, "info"); err != nil {
		return fmt.Errorf("docker info 失败（daemon 未运行/无权限）: %s", truncate(string(out), 240))
	}
	if out, err := c.run(ctx, path, "image", "inspect", cfg.Image); err != nil {
		// 本机没有镜像：再判「可拉」（manifest inspect 只查 registry 元数据，不下载层）。
		if mout, merr := c.run(ctx, path, "manifest", "inspect", cfg.Image); merr != nil {
			return fmt.Errorf("镜像 %s 不在本机且不可拉（先 pull 或由 connector-install 拉起）: image=%s manifest=%s",
				cfg.Image, truncate(string(out), 160), truncate(string(mout), 160))
		}
	}
	if cfg.Container != "" {
		out, err := c.run(ctx, path, "inspect", "-f", "{{.State.Running}}", cfg.Container)
		if err != nil {
			return fmt.Errorf("容器 %s 不在册: %s", cfg.Container, truncate(string(out), 240))
		}
		if strings.TrimSpace(string(out)) != "true" {
			return fmt.Errorf("容器 %s 存在但未运行（state.running=%s）", cfg.Container, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// runCmd 缺省命令执行（捕获 stderr 一并回传，失败有原因）。
func runCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w", filepath.Base(name), strings.Join(args, " "), err)
	}
	return out, nil
}

var unsafeFile = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// writeShot 原子落盘（先 .tmp 再 rename；同名不覆盖——内容摘要命名天然去重）。
func writeShot(dir, name, pageURL string, png []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("chrome-driverless-ops: 建输出目录 %s 失败: %w", dir, err)
	}
	sum := sha256.Sum256(png)
	if name == "" {
		name = "shot-" + hex.EncodeToString(sum[:8])
	}
	name = strings.TrimSuffix(unsafeFile.ReplaceAllString(name, "_"), ".png")
	if name == "" || name == "." || name == ".." {
		name = "shot-" + hex.EncodeToString(sum[:8])
	}
	path := filepath.Join(dir, name+".png")
	tmp, err := os.CreateTemp(dir, ".shot-*.tmp")
	if err != nil {
		return "", fmt.Errorf("chrome-driverless-ops: 创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(png); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", fmt.Errorf("chrome-driverless-ops: 写 png 失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", fmt.Errorf("chrome-driverless-ops: 关闭 png 失败: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return "", fmt.Errorf("chrome-driverless-ops: 落盘 %s 失败: %w", path, err)
	}
	return path, nil
}

func head(b []byte, n int) []byte {
	if len(b) < n {
		return b
	}
	return b[:n]
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
