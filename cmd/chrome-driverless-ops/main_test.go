package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunScreenshotEnvelope(t *testing.T) {
	png := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("x")...)
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"result":{"image":"`+base64.StdEncoding.EncodeToString(png)+`","url":"https://example.test/"}}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	t.Setenv("CHROME_DRIVERLESS_BASE_URL", srv.URL)
	t.Setenv("CHROME_DRIVERLESS_OUTPUT_DIR", dir)

	in := `{"op":"screenshot","payload":{"url":"https://example.test/","name":"cli-shot"}}`
	var out, errOut bytes.Buffer
	if code := run([]string{"screenshot", "--payload-file", "-"}, strings.NewReader(in), &out, &errOut); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut.String())
	}
	var env outEnvelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("出站信封不可解析: %v (%s)", err, out.String())
	}
	if !env.OK || len(env.Result) == 0 {
		t.Fatalf("应成功，got %s", out.String())
	}
	var res struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(env.Result, &res); err != nil {
		t.Fatal(err)
	}
	if res.Path != filepath.Join(dir, "cli-shot.png") {
		t.Fatalf("落盘路径错: %q", res.Path)
	}
	if _, err := os.Stat(res.Path); err != nil {
		t.Fatalf("png 未落盘: %v", err)
	}
}

func TestRunRejectsOpMismatch(t *testing.T) {
	var out, errOut bytes.Buffer
	in := `{"op":"probe","payload":{}}`
	if code := run([]string{"screenshot", "--payload-file", "-"}, strings.NewReader(in), &out, &errOut); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(out.String(), `"ok":false`) || !strings.Contains(out.String(), "op 不一致") {
		t.Fatalf("op 错位应显式失败，got %s", out.String())
	}
}

func TestRunUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(nil, strings.NewReader(""), &out, &errOut); code != 2 {
		t.Fatalf("无 op 应 exit 2，got %d", code)
	}
}

func TestRunBadConfig(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"probe", "--config", "/nonexistent/config.json"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(out.String(), `"ok":false`) {
		t.Fatalf("坏配置应信封失败，got %s", out.String())
	}
}
