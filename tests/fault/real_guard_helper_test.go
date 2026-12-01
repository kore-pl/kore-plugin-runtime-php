//go:build linux

// 真实故障套件的 guard 场景夹具：全部走生产路径——phpop.Call(exec=nil) 时
// 执行面是真实 Runtime（宿主 php 探测 + ResolveBin），守护 io 是真实
// systemGuardIO（os/exec + setsid + /proc），没有任何测试替身。
package fault

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-runtime-php/internal/phpop"
)

// guardReadyBudget 是等待真实 php 子进程把启动标记写进守护日志的上限。
const guardReadyBudget = 15 * time.Second

// guardCrashBudget 是等待生产 guard 观测到子进程死亡（crashed）的上限。
const guardCrashBudget = 20 * time.Second

// reapedBudget 是等待生产 Wait 回收子进程（kill(pid,0)=ESRCH）的上限。
const reapedBudget = 10 * time.Second

// writePHPFile 写一个真实 php 入口脚本（regular file，guard validateSpec 要求）。
func writePHPFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("写入 php 入口脚本 %s 失败: %v", path, err)
	}
	return path
}

// jsonString 把字符串编码为 JSON 字面量（路径含特殊字符也不拼错）。
// helper_test.go 的 jsonString 面向 faultExecutor 合成矩阵，本夹具不复用它，
// 保证真实套件与合成矩阵互不依赖。
func guardJSONString(value string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return `""`
	}
	return string(encoded)
}

// guardAdd 通过生产 guard.add 注册一个被守护应用（真实校验与 apps.json 落盘）。
func guardAdd(t *testing.T, stateRoot, name, dir, script string) {
	t.Helper()
	params := fmt.Sprintf(`{"name":%s,"dir":%s,"script":%s}`,
		guardJSONString(name), guardJSONString(dir), guardJSONString(script))
	raw, perr := phpop.Call("runtime-php.guard.add", json.RawMessage(params), stateRoot, nil)
	if perr != nil {
		t.Fatalf("guard.add 失败（%s: %s）: %s", perr.Code, perr.Message, raw)
	}
}

// guardStart 通过生产 guard.start 拉起指定应用：真实 setsid 子进程 + 运行态落盘。
// 返回应用行（PID / 日志路径 / 状态）。
func guardStart(t *testing.T, stateRoot, name string) phpop.GuardApp {
	t.Helper()
	params := fmt.Sprintf(`{"names":[%s]}`, guardJSONString(name))
	raw, perr := phpop.Call("runtime-php.guard.start", json.RawMessage(params), stateRoot, nil)
	if perr != nil {
		t.Fatalf("guard.start 失败（%s: %s）: %s", perr.Code, perr.Message, raw)
	}
	var result phpop.GuardActionResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("guard.start 结果不可解析（%v）: %s", err, raw)
	}
	if result.Failed != 0 || len(result.Apps) != 1 {
		t.Fatalf("guard.start 结果异常: %s", raw)
	}
	app := result.Apps[0]
	if app.State != phpop.GuardRunning || app.PID <= 0 {
		t.Fatalf("guard.start 未拉起运行中的 php 子进程: %s", raw)
	}
	return app
}

// guardList 通过生产 guard.list 读取实时状态。
func guardList(t *testing.T, stateRoot, name string) phpop.GuardApp {
	t.Helper()
	raw, perr := phpop.Call("runtime-php.guard.list", json.RawMessage(`{}`), stateRoot, nil)
	if perr != nil {
		t.Fatalf("guard.list 失败（%s: %s）: %s", perr.Code, perr.Message, raw)
	}
	var result phpop.GuardListResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("guard.list 结果不可解析（%v）: %s", err, raw)
	}
	for _, app := range result.Apps {
		if app.Name == name {
			return app
		}
	}
	t.Fatalf("guard.list 未返回应用 %q: %s", name, raw)
	return phpop.GuardApp{}
}

// guardStop 通过生产 guard.stop 停止指定应用（真实 SIGTERM→SIGKILL 预算升级）。
func guardStop(t *testing.T, stateRoot, name string) phpop.GuardApp {
	t.Helper()
	params := fmt.Sprintf(`{"names":[%s]}`, guardJSONString(name))
	raw, perr := phpop.Call("runtime-php.guard.stop", json.RawMessage(params), stateRoot, nil)
	if perr != nil {
		t.Fatalf("guard.stop 失败（%s: %s）: %s", perr.Code, perr.Message, raw)
	}
	var result phpop.GuardActionResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("guard.stop 结果不可解析（%v）: %s", err, raw)
	}
	if len(result.Apps) != 1 {
		t.Fatalf("guard.stop 结果异常: %s", raw)
	}
	return result.Apps[0]
}

// startGuardPHP 组装一个真实 php 守护场景：注册 + 拉起，返回应用行。
// 目录落在 stateRoot 之内（guard ValidateRoot 的白名单项），脚本是真实 .php 文件。
func startGuardPHP(t *testing.T, stateRoot, name, scriptBody string) phpop.GuardApp {
	t.Helper()
	appDir := filepath.Join(stateRoot, name+"-app")
	if err := os.MkdirAll(appDir, 0o750); err != nil {
		t.Fatalf("创建应用目录 %s 失败: %v", appDir, err)
	}
	script := writePHPFile(t, appDir, "entry.php", scriptBody)
	guardAdd(t, stateRoot, name, appDir, script)
	return guardStart(t, stateRoot, name)
}

// waitLogMarker 轮询守护日志直到出现标记：证明真实 php 子进程已经跑起来
// 并且它的 stdout 真实落在插件自有的日志面。
func waitLogMarker(t *testing.T, logPath, marker string) string {
	t.Helper()
	deadline := time.Now().Add(guardReadyBudget)
	var content string
	for {
		data, err := os.ReadFile(logPath)
		if err == nil {
			content = string(data)
			if strings.Contains(content, marker) {
				return content
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待守护日志标记 %q 超时（%s）；日志原文：\n%s", marker, guardReadyBudget, content)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// phpExePath 返回 /proc/<pid>/exe 的真实目标；进程已消失时返回空串。
// 这是「子进程是真实 php」的内核级证据：exe 链到 php 二进制本身。
func phpExePath(pid int) string {
	target, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	if err != nil {
		return ""
	}
	return target
}

// requireRealPHPChild 断言拉起的是真实 php 子进程（exe 链到 php 二进制），
// 不是 shell 替身或测试二进制。
func requireRealPHPChild(t *testing.T, php realPHP, pid int) {
	t.Helper()
	exe := phpExePath(pid)
	if exe == "" {
		t.Fatalf("pid=%d 的 /proc/exe 不可读（进程不是本测试拉起的真实 php 子进程）", pid)
	}
	base := filepath.Base(exe)
	if !strings.HasPrefix(base, "php") {
		t.Fatalf("子进程 exe=%q 不是 php 二进制（真实 php 子进程证据不成立；生产解析路径 %q）", exe, php.Path)
	}
}

// waitGuardCrashed 轮询生产 guard.list 直到应用进入 crashed 且 exit_code 已被
// recordExit 提交为 -1（信号死亡）。只等到「crashed」会读到 probe 失效与
// recordExit 落盘之间的中间态（exit_code 缺省 0），两者必须同时成立才收敛。
func waitGuardCrashed(t *testing.T, stateRoot, name string) phpop.GuardApp {
	t.Helper()
	deadline := time.Now().Add(guardCrashBudget)
	for {
		app := guardList(t, stateRoot, name)
		if app.State == phpop.GuardCrashed && app.ExitCode == -1 {
			return app
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 guard 观测 crashed（exit_code=-1）超时（%s）；最后状态：%+v", guardCrashBudget, app)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitProcessReaped 轮询直到内核回收子进程（kill(pid,0) 必须返回 ESRCH）：
// 生产 guard 的 Wait goroutine 不留僵尸。
func waitProcessReaped(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(reapedBudget)
	for {
		if !processAlive(pid) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("真实 php 子进程 pid=%d 未被生产 Wait 回收（%s 内 kill(pid,0) 仍成功）", pid, reapedBudget)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
