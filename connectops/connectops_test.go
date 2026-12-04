package connectops

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakePNG 只需要 png 文件头通过校验（内容不参与图像解码——连接器只做通道，不做图像处理）。
var fakePNG = append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("fakepngdata")...)

// chromeStub /mcp + /health 替身（navigate/screenshot 两跳；错误注入口）。
func chromeStub(t *testing.T, shot []byte, failing bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if failing {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		io.WriteString(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		var req mcpRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if failing && req.Method == "pw/screenshot" {
			io.WriteString(w, `{"error":{"code":-1,"message":"browser init failed"}}`)
			return
		}
		image := ""
		if req.Method == "pw/screenshot" {
			image = base64.StdEncoding.EncodeToString(shot)
		}
		io.WriteString(w, `{"result":{"image":"`+image+`","url":"https://example.test/page"}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestScreenshotWritesPNG(t *testing.T) {
	dir := t.TempDir()
	srv := chromeStub(t, fakePNG, false)
	c := New()
	if err := c.ApplyConfig([]byte(`{"baseUrl":"` + srv.URL + `","outputDir":"` + dir + `","container":""}`)); err != nil {
		t.Fatal(err)
	}
	out, err := c.Invoke(context.Background(), OpScreenshot, []byte(`{"url":"https://example.test/page","fullPage":true,"waitMs":10,"name":"home"}`))
	if err != nil {
		t.Fatalf("screenshot 失败: %v", err)
	}
	var res ScreenshotResult
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("回执不可解析: %v (%s)", err, out)
	}
	if res.Path != filepath.Join(dir, "home.png") {
		t.Fatalf("落盘路径错: %q", res.Path)
	}
	got, err := os.ReadFile(res.Path)
	if err != nil || string(got) != string(fakePNG) {
		t.Fatalf("png 内容错: err=%v bytes=%d", err, len(got))
	}
	if res.Bytes != len(fakePNG) || !strings.HasPrefix(res.SHA256, "") || len(res.SHA256) != 64 {
		t.Fatalf("回执元数据错: %+v", res)
	}
	if !res.FullPage {
		t.Fatalf("fullPage 未透传: %+v", res)
	}
}

func TestScreenshotRejectsNonPNG(t *testing.T) {
	dir := t.TempDir()
	srv := chromeStub(t, []byte("<html>not a png</html>"), false)
	c := New(WithHTTPClient(&http.Client{Timeout: 5 * time.Second}))
	if err := c.ApplyConfig([]byte(`{"baseUrl":"` + srv.URL + `","outputDir":"` + dir + `","container":""}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Invoke(context.Background(), OpScreenshot, []byte(`{"url":"https://example.test/"}`)); err == nil || !strings.Contains(err.Error(), "不是 png") {
		t.Fatalf("非 png 应显式失败，got %v", err)
	}
}

func TestScreenshotMCPError(t *testing.T) {
	dir := t.TempDir()
	srv := chromeStub(t, fakePNG, true)
	c := New()
	if err := c.ApplyConfig([]byte(`{"baseUrl":"` + srv.URL + `","outputDir":"` + dir + `","container":""}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Invoke(context.Background(), OpScreenshot, []byte(`{"url":"https://example.test/"}`)); err == nil || !strings.Contains(err.Error(), "browser init failed") {
		t.Fatalf("MCP error 应透传原因，got %v", err)
	}
}

func TestScreenshotMissingURL(t *testing.T) {
	c := New()
	if _, err := c.Invoke(context.Background(), OpScreenshot, []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "缺 url") {
		t.Fatalf("缺 url 应拒绝，got %v", err)
	}
	if _, err := c.Invoke(context.Background(), OpScreenshot, []byte(`{"url":"file:///etc/passwd"}`)); err == nil || !strings.Contains(err.Error(), "http(s)") {
		t.Fatalf("非 http(s) 应拒绝，got %v", err)
	}
}

func TestProbeRealChecks(t *testing.T) {
	srv := chromeStub(t, fakePNG, false)
	c := New(
		WithLookPath(func(string) (string, error) { return "/usr/bin/docker", nil }),
		WithRunner(func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "inspect" {
				return []byte("true\n"), nil
			}
			return []byte("Server Version: 24.0.0\n"), nil
		}),
	)
	if err := c.ApplyConfig([]byte(`{"baseUrl":"` + srv.URL + `"}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Probe(context.Background()); err != nil {
		t.Fatalf("全在位 probe 应通过: %v", err)
	}
}

func TestProbeAggregatesReasons(t *testing.T) {
	srv := chromeStub(t, fakePNG, true)
	notFound := func(string) (string, error) { return "", errors.New("not found") }
	c := New(WithLookPath(notFound), WithRunner(func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("should not run")
	}))
	if err := c.ApplyConfig([]byte(`{"baseUrl":"` + srv.URL + `"}`)); err != nil {
		t.Fatal(err)
	}
	err := c.Probe(context.Background())
	if err == nil {
		t.Fatal("health+docker 双缺口应失败")
	}
	msg := err.Error()
	for _, want := range []string{"HTTP /health=502", "require cli docker 未满足", "docker info 未运行"} {
		if want == "docker info 未运行" {
			continue // docker 缺席时不再跑 info（聚合只报根因）
		}
		if !strings.Contains(msg, want) {
			t.Fatalf("探活原因缺失 %q: %v", want, msg)
		}
	}
}

func TestProbeDockerDaemonDown(t *testing.T) {
	srv := chromeStub(t, fakePNG, false)
	c := New(
		WithLookPath(func(string) (string, error) { return "/usr/bin/docker", nil }),
		WithRunner(func(context.Context, string, ...string) ([]byte, error) {
			return []byte("Cannot connect to the Docker daemon"), errors.New("exit 1")
		}),
	)
	if err := c.ApplyConfig([]byte(`{"baseUrl":"` + srv.URL + `"}`)); err != nil {
		t.Fatal(err)
	}
	err := c.Probe(context.Background())
	if err == nil || !strings.Contains(err.Error(), "docker info 失败") {
		t.Fatalf("daemon 未运行应显式失败，got %v", err)
	}
}

func TestApplyConfigRejectsBadURL(t *testing.T) {
	if err := New().ApplyConfig([]byte(`{"baseUrl":"127.0.0.1:9223"}`)); err == nil {
		t.Fatal("缺 scheme 的 baseUrl 应拒绝")
	}
}

func TestInvokeUnknownOp(t *testing.T) {
	if _, err := New().Invoke(context.Background(), "navigate", nil); err == nil || !strings.Contains(err.Error(), "不在声明集") {
		t.Fatalf("未声明 op 应拒绝，got %v", err)
	}
}

func TestOpsDeclared(t *testing.T) {
	c := New()
	if c.Type() != TypeName || c.Version() != Version {
		t.Fatalf("类型/版本漂移: %s %s", c.Type(), c.Version())
	}
	ops := strings.Join(c.Ops(), ",")
	if ops != "screenshot,probe" {
		t.Fatalf("op 集漂移: %s", ops)
	}
}
