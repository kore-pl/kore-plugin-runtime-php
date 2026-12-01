// 真实故障套件（task-168）的门控与 skip 打印。真实用例默认不执行，只有
// KORE_REAL_FAULT=1 才进入；未开启时打印 skip 原文（含门控当前值与场景说明）
// 后跳过，避免「静默跳过」被误读成「真的通过」。
//
// 四类真实注入（真实 php 子进程 SIGKILL / 真实慢子进程 + 生产停止预算 /
// 真实内核 ENOSPC / 真实 systemd scope 32M OOM）全部走生产路径
// internal/phpop（guard 拉起真实 php + pin/apps.json 落盘），不复用
// helper_test.go 的 faultExecutor 合成注入面；合成矩阵继续作为协议码映射
// 回归面保留，两者叠加覆盖「真实故障事实」与「协议错误面」。
package fault

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-php/internal/phpop"
)

// realFaultGate 是真实故障套件的环境门控：只有值为 "1" 时才真正注入。
const realFaultGate = "KORE_REAL_FAULT"

// requireRealFault 检查门控；未开启时打印原因并跳过。
// 原因同时用 fmt.Printf 打到测试输出（-v 下可见）并作为 t.Skip 的原文，
// 门控状态必须可核对，不能只是一行 SKIP。
func requireRealFault(t *testing.T, scenario string) {
	t.Helper()
	if os.Getenv(realFaultGate) == "1" {
		return
	}
	reason := fmt.Sprintf(
		"环境门控未开启：只有 %s=1 才运行真实故障用例（%s）；当前 %s=%q（默认 go test 不拉起真实 php 子进程、不碰生产停止预算/内核 ENOSPC/cgroup OOM）",
		realFaultGate, scenario, realFaultGate, os.Getenv(realFaultGate))
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// skipRealFault 打印真实环境缺失的具体原因（含复现命令与原始输出）并跳过当前用例。
// 环境确实不具备时跳过，不把缺失伪装成通过；具备时用例硬跑。
func skipRealFault(t *testing.T, reason string) {
	t.Helper()
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// requireBin 返回 PATH 中的可执行文件绝对路径；缺失时打印复现命令并跳过，
// 不把「机器上没装这个命令」写成用例失败，也不静默跳过。
func requireBin(t *testing.T, name, hint string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：PATH 中无 %s（%v）；%s", name, err, hint))
	}
	return path
}

// realPHP 是一次生产路径 php 探测结果：默认版本号与二进制路径。
type realPHP struct {
	Version string
	Path    string
}

// requirePHPInstalled 用生产 versions 方法探测宿主 php：真实 php 子进程是四类
// 真实注入的共同前提；缺失时打印生产降级提示与复现命令后 skip，不伪装通过。
func requirePHPInstalled(t *testing.T) realPHP {
	t.Helper()
	raw, perr := phpop.Call("runtime-php.versions", json.RawMessage(`{}`), t.TempDir(), nil)
	if perr != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：生产 versions 探测失败（%s：%s）；复现命令 `apt install php-cli`", perr.Code, perr.Message))
	}
	var result phpop.VersionsResult
	if err := json.Unmarshal(raw, &result); err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：versions 结果不可解析（%v；原文：%s）", err, string(raw)))
	}
	if result.Count == 0 {
		skipRealFault(t, fmt.Sprintf("不可用环境：宿主未检测到 PHP（%s）；真实 php 子进程无法拉起；复现命令 `apt install php-cli`", phpop.NoPHPHint))
	}
	entry := result.Versions[0]
	for _, item := range result.Versions {
		if item.IsDefault {
			entry = item
			break
		}
	}
	return realPHP{Version: entry.Version, Path: entry.Path}
}

// requirePHPExtension 断言生产 info 方法报告宿主 php 装有给定扩展（如 pcntl）；
// 缺失时打印探测原文与复现命令后 skip。
func requirePHPExtension(t *testing.T, php realPHP, extension string) {
	t.Helper()
	params := fmt.Sprintf(`{"version":%s}`, jsonString(php.Version))
	raw, perr := phpop.Call("runtime-php.info", json.RawMessage(params), t.TempDir(), nil)
	if perr != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：生产 info 探测失败（%s：%s）", perr.Code, perr.Message))
	}
	var result phpop.InfoResult
	if err := json.Unmarshal(raw, &result); err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：info 结果不可解析（%v；原文：%s）", err, string(raw)))
	}
	for _, name := range result.Extensions {
		if strings.EqualFold(name, extension) {
			return
		}
	}
	skipRealFault(t, fmt.Sprintf("不可用环境：php %s 未加载 %s 扩展（已加载：%s）；复现命令 `apt install php-cli` 后核对 php -m",
		php.Version, extension, strings.Join(result.Extensions, ",")))
}

// lastNonEmptyLine 取多行输出的最后一条非空行（报错带原文，不刷屏）。
func lastNonEmptyLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}
