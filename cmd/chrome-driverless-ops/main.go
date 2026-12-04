// chrome-driverless-ops —— chrome-driverless ConnectorOps 的 CLI 通道信封可执行。
//
// 协议（core_system_workservice/connectors/opschannel.go CLIChannel）：
//
//	<binary> <op> --payload-file -
//	  stdin : {"op":"screenshot","payload":{...}}
//	  stdout: {"ok":true,"result":{...}} | {"ok":false,"error":"..."}
//
// 本可执行零参数状态机：op 从 argv + 信封双证一致；配置从 --config JSON 文件 + env 合并
// （env 仅声明值，零凭据）。exit 0=已按信封给出结论；2=用法错误。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/friddle/chrome-driverless/connectops"
)

// inEnvelope CLI 通道入站信封。
type inEnvelope struct {
	Op      string          `json:"op"`
	Scheme  string          `json:"scheme,omitempty"`
	Payload json.RawMessage `json:"payload"`
}

// outEnvelope CLI 通道出站信封。
type outEnvelope struct {
	OK       bool            `json:"ok"`
	Result   json.RawMessage `json:"result,omitempty"`
	Error    string          `json:"error,omitempty"`
	Decision string          `json:"decision,omitempty"`
}

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("chrome-driverless-ops", flag.ContinueOnError)
	fs.SetOutput(stderr)
	payloadFile := fs.String("payload-file", "-", "入站信封 JSON 文件（- = stdin）")
	configFile := fs.String("config", "", "配置 JSON 文件（env 同名变量可覆盖）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		fmt.Fprintln(stderr, "用法: chrome-driverless-ops <screenshot|probe> --payload-file -")
		return 2
	}
	op := strings.TrimSpace(fs.Arg(0))

	cfg, err := loadConfig(*configFile)
	if err != nil {
		writeErr(stdout, err)
		return 0
	}
	c := connectops.New()
	if err := c.ApplyConfig(cfg); err != nil {
		writeErr(stdout, err)
		return 0
	}

	var raw []byte
	if strings.TrimSpace(*payloadFile) == "-" {
		raw, err = io.ReadAll(io.LimitReader(stdin, 8<<20))
	} else {
		raw, err = os.ReadFile(*payloadFile)
	}
	if err != nil {
		writeErr(stdout, fmt.Errorf("读入站信封失败: %w", err))
		return 0
	}
	payload, err := unwrapPayload(raw, op)
	if err != nil {
		writeErr(stdout, err)
		return 0
	}
	res, err := c.Invoke(stdinCtx(), op, payload)
	if err != nil {
		writeErr(stdout, err)
		return 0
	}
	out, err := json.Marshal(outEnvelope{OK: true, Result: res})
	if err != nil {
		writeErr(stdout, fmt.Errorf("出站信封编码失败: %w", err))
		return 0
	}
	fmt.Fprintln(stdout, string(out))
	return 0
}

// unwrapPayload 认两种入站：CLI 通道信封 {op,payload} 与裸 payload（人肉调试便利）。
func unwrapPayload(raw []byte, op string) ([]byte, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return []byte("{}"), nil
	}
	var env inEnvelope
	if err := json.Unmarshal(raw, &env); err == nil && (env.Op != "" || len(env.Payload) > 0) {
		if env.Op != "" && env.Op != op {
			return nil, fmt.Errorf("op 不一致：argv=%q 信封=%q（拒绝错位调用）", op, env.Op)
		}
		if len(env.Payload) == 0 || string(env.Payload) == "null" {
			return []byte("{}"), nil
		}
		return env.Payload, nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("入站不是 JSON 对象: %w", err)
	}
	return raw, nil
}

// loadConfig 配置来源：--config 文件 → env（CHROME_DRIVERLESS_*）覆盖。
func loadConfig(path string) ([]byte, error) {
	cfg := map[string]any{}
	if strings.TrimSpace(path) != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读配置失败: %w", err)
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("配置不是 JSON 对象: %w", err)
		}
	}
	set := func(key, env string) {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			cfg[key] = v
		}
	}
	set("baseUrl", "CHROME_DRIVERLESS_BASE_URL")
	set("outputDir", "CHROME_DRIVERLESS_OUTPUT_DIR")
	set("image", "CHROME_DRIVERLESS_IMAGE")
	set("container", "CHROME_DRIVERLESS_CONTAINER")
	set("dockerBin", "CHROME_DRIVERLESS_DOCKER_BIN")
	if v := strings.TrimSpace(os.Getenv("CHROME_DRIVERLESS_TIMEOUT_SEC")); v != "" {
		var sec int
		if _, err := fmt.Sscanf(v, "%d", &sec); err == nil && sec > 0 {
			cfg["timeoutSec"] = sec
		}
	}
	if len(cfg) == 0 {
		return nil, nil
	}
	return json.Marshal(cfg)
}

func writeErr(w io.Writer, err error) {
	out, _ := json.Marshal(outEnvelope{OK: false, Error: err.Error()})
	fmt.Fprintln(w, string(out))
}
