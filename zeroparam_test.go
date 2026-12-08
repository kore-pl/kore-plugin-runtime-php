package main

// G-33 A1 回归：从 info.json 里选一个真实声明为 system:admin 的写方法，
// 走本仓 dispatch 入口，用零可选参数验证「不返回 E_INVALID」且写面真的执行。
// 全程使用仓内 in-process 替身（testConfig/testLogger）与 t.TempDir 隔离状态目录：
// 不探测宿主 PHP、不读宿主文件、不拉子进程、不提权、不需要 root。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-php/internal/phpop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// adminZeroParamEnvCodes 是允许记为用户可见环境性结局的错误码字面量
// （SDK v0.1.3 未必为三者都定义了常量，故按 wire 码字符串比对）。
var adminZeroParamEnvCodes = map[string]bool{
	"E_NEED_ROOT": true, "E_UNAVAILABLE": true, "E_CONFIRM_REQUIRED": true,
}

// TestAdminUseZeroParamViaDispatch 证明 system:admin 写方法 runtime-php.use
// 的零参数调用确实抵达写面，而不是被参数校验挡回后的假成功，并显式排除 E_INVALID。
//
// use 的入参形状 useParams 只有可选的 version 字段：`{}`（零可选参数）是真实
// 合法入参，语义为「清除默认版本钉住、恢复跟随 PATH」，一处真实写操作，
// 不需要凭空猜任何必填目标。写面 clearPin 会删掉 <state>/default-version.json，
// 因此「预置钉住文件 → 调 dispatch → 断言文件消失」直接证明执行面被调用。
func TestAdminUseZeroParamViaDispatch(t *testing.T) {
	// 1) 证据化选方法：方法级能力必须来自本仓 info.json，不靠猜。
	payload, err := os.ReadFile("info.json")
	if err != nil {
		t.Fatalf("读取本仓 info.json 失败: %v", err)
	}
	var manifest struct {
		MethodCapabilities map[string]string `json:"method_capabilities"`
	}
	if err := json.Unmarshal(payload, &manifest); err != nil {
		t.Fatalf("解析本仓 info.json 失败: %v", err)
	}
	const method = "runtime-php.use"
	if got := manifest.MethodCapabilities[method]; got != "system:admin" {
		t.Fatalf("%s 方法级能力=%q，期望 system:admin（不是写方法则本用例失去意义）", method, got)
	}

	// 2) 本仓既有 in-process 替身 + 隔离状态目录：root 指向 t.TempDir()，
	//    绝不落到 testConfig 里面向生产的 /var/lib/kore/php。
	cfg := testConfig()
	cfg.root = t.TempDir()
	logger := testLogger()

	pinPath := filepath.Join(cfg.root, phpop.PinFileName)
	seed := []byte(`{"version":"8.2.20","path":"/opt/php82/bin/php","bin_dir":"/opt/php82/bin"}`)
	if err := os.WriteFile(pinPath, seed, 0o600); err != nil {
		t.Fatalf("预置钉住记录失败: %v", err)
	}

	call := func(params string) *pluginapi.Response {
		t.Helper()
		req := &pluginapi.Request{
			Type: pluginapi.TypeRequest, ID: "a1-zero-param", ReqID: "a1-zero-param",
			Method: method, Params: json.RawMessage(params),
		}
		resp, shutdown := dispatch(req, cfg, logger)
		if shutdown {
			t.Fatalf("%s 不应触发 shutdown", method)
		}
		return resp
	}

	// 3) 对照组：非法参数必须 E_INVALID 且写面不被触达。
	//    证明本用例的成功不是「无论参数如何都返回成功」的假通过。
	bad := call(`{"not_a_use_field":1}`)
	if bad.Error == nil || bad.Error.Code != pluginapi.E_INVALID {
		t.Fatalf("非法参数期望 E_INVALID，实际 %+v", bad.Error)
	}
	if _, err := os.Stat(pinPath); err != nil {
		t.Fatalf("参数校验失败却触达了写面（钉住文件被删）: %v", err)
	}

	// 4) 主角：零可选参数 `{}` 经 dispatch 调用 system:admin 写方法。
	resp := call(`{}`)
	if resp.Error != nil {
		if resp.Error.Code == pluginapi.E_INVALID {
			t.Fatalf("%s 零参数调用返回 E_INVALID: %s", method, resp.Error.Message)
		}
		if adminZeroParamEnvCodes[resp.Error.Code] {
			t.Logf("环境性允许结局: code=%s message=%s", resp.Error.Code, resp.Error.Message)
			return
		}
		t.Fatalf("%s 零参数调用返回未预期错误: code=%s message=%s",
			method, resp.Error.Code, resp.Error.Message)
	}

	var result struct {
		Cleared bool   `json:"cleared"`
		Hint    string `json:"hint"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("解析 %s 结果失败: %v（%s）", method, err, resp.Result)
	}
	if !result.Cleared || !strings.Contains(result.Hint, "PATH") {
		t.Fatalf("%s 零参数结果不像清除钉住: %s", method, resp.Result)
	}
	// 写面真到达的唯一硬证据：预置的钉住文件被 clearPin 删除。
	if _, err := os.Stat(pinPath); !os.IsNotExist(err) {
		t.Fatalf("钉住文件仍在（stat err=%v），写面 clearPin 未被调用 —— 属参数校验后的假成功", err)
	}
}
