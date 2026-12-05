//go:build linux

// 真实 cgroup 内存软限用例（task-169 重写）：资源红线是目标，不是斩杀线。
//
// 旧实现用 systemd 瞬时 scope 施加 MemoryMax=32M，让 php 撞硬限触发 memcg OOM
// 被 SIGKILL，断言 exit_code=-1。这与「被动被杀在任何情况下都不允许」冲突。
//
// 新实现只施加 memory.high 软限（公共基础设施见 cgroup_softlimit_test.go）：
//  1. 在当前进程所属 cgroup 的可写祖先上直接建委派子树（不经 systemd-run），
//     memory.max / memory.swap.max 显式钉在 max——内核没有可执行的斩杀线；
//  2. PATH 缝注入的 php 包装器先把自己登记进子树，再把软限设为
//     「当前用量 + 4 MiB」后 exec 真实解释器，保证生产 guard 拉起的 php 子进程
//     从启动起就在软限内；版本探测（-v/-m/-i 等）只透传，不登记子树、不收紧软限，
//     避免把 5s 命令超时耗在节流上；
//  3. 观测到高水位事件后把软限升到 64 MiB（仍无硬限），让 php 正常完成；
//  4. 生产 guard 照常拉起真实 php，断言 high ≥ 1、oom / oom_kill 恒为 0、php
//     存活且最终正常退出（不是 crashed / exit_code=-1）。
//
// 依赖 cgroup v2 + 已委派 memory 控制器的祖先；环境不具备时 skip 并打印原因。
// 真实注入仍由 KORE_REAL_FAULT=1 门控，单独验收命令：
// `KORE_REAL_FAULT=1 go test -count=1 -run TestRealCgroup ./tests/fault/`
package fault

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-runtime-php/internal/phpop"
)

const (
	// cgroupSoftHeadroom 是软限余量：php 解释器启动后越过它即触发高水位节流，
	// 但 memory.high 不会杀进程。
	cgroupSoftHeadroom = 4 << 20
	// cgroupRelaxedHigh 是观测到高水位后放开到的软限：给 php 足够空间完成，
	// 同时保持「非 max」。
	cgroupRelaxedHigh = 64 << 20
	// phpSoftHighBudget 是等待内核高水位事件的上限。
	phpSoftHighBudget = 45 * time.Second
)

// phpSoftScript 是软限组的 php 入口：解掉 memory_limit 后分配并触碰约 8 MiB
// （越过 4 MiB 余量被节流但不被杀），打启动标记后 sleep 2 秒正常退出。
const phpSoftScript = `<?php
ini_set('memory_limit', '-1');
$hold = str_repeat('x', 8 * 1024 * 1024);
fwrite(STDOUT, "rphp-soft up pid=" . getmypid() . " bytes=" . strlen($hold) . "\n");
sleep(2);
fwrite(STDOUT, "rphp-soft exiting normally\n");
`

// TestRealCgroupMemoryHighPHPChild 真实 cgroup 内存软限（生产 guard 路径）：
// 委派子树内先收紧 memory.high，观测到节流后放开；生产 guard 拉起真实 php 子进程。
// 断言内核高水位节流真的发生、oom/oom_kill 恒为 0、php 存活且正常退出。
func TestRealCgroupMemoryHighPHPChild(t *testing.T) {
	requireRealFault(t, "委派 cgroup 子树 memory.high 软限节流生产 guard 拉起的真实 php 子进程")
	// 先在生产探测阶段（PATH 未改写）取到真实 php 路径；包装器据此 exec 真解释器。
	php := requirePHPInstalled(t)
	cgroupDir := createFaultCgroup(t, "runtime-php")

	stateRoot := t.TempDir()
	wrapperDir := t.TempDir()
	writePHPWrapper(t, wrapperDir, cgroupDir, php.Path)
	// PATH 缝注入：生产 guard 经 ResolveBin 解析 php 时命中包装器 → 进入委派子树。
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	app := startGuardPHP(t, stateRoot, "fault-soft", phpSoftScript)
	pid := app.PID
	t.Cleanup(func() {
		if processAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	// 证据 1：内核高水位节流真的触发（memory.high 是节流线，不是斩杀线）。
	waitCgroupHigh(t, cgroupDir, 1, phpSoftHighBudget)
	// 软限期间子进程必须存活，且内核 /proc 事实证明它就是真实 php。
	requireProcessAlive(t, pid, "")
	requireRealPHPChild(t, php, pid)
	softExe := phpExePath(pid)
	// 放开到 64 MiB（仍无硬限），让被节流的 8 MiB 分配继续推进。
	writeMemoryHigh(t, cgroupDir, cgroupRelaxedHigh)

	// 证据 2：php 已在软限内跑起来，8 MiB 分配完成的启动标记落到守护日志。
	logContent := waitLogMarker(t, app.LogPath, "rphp-soft up pid=")
	if !strings.Contains(logContent, "bytes=8388608") {
		t.Fatalf("守护日志缺 php 8 MiB 分配标记：\n%s", logContent)
	}

	// 证据 3：php 正常退出并被生产 Wait 回收（kill(pid,0)=ESRCH，不留僵尸）。
	waitProcessReaped(t, pid)

	// 证据 4：最终内核记账——高水位节流发生过，但没有任何 OOM 斩杀。
	events := readCgroupEvents(t, cgroupDir)
	if events.High < 1 {
		t.Fatalf("memory.events high=%d，期望 ≥1（软限未触发，用例没有验证到节流）\n%s",
			events.High, events.raw)
	}
	if events.OOM != 0 || events.OOMKill != 0 {
		t.Fatalf("软限期间出现 OOM 事件（违反资源红线）：oom=%d oom_kill=%d\n%s",
			events.OOM, events.OOMKill, events.raw)
	}

	// 证据 5：生产观测面不是信号死亡——允许 running 或正常退出（exit_code=0）。
	final := guardList(t, stateRoot, "fault-soft")
	if final.ExitCode == -1 {
		t.Fatalf("php 子进程被信号终止（exit_code=-1，违反资源红线）：%+v", final)
	}
	if final.State != phpop.GuardRunning && final.ExitCode != 0 {
		t.Fatalf("guard.list 最终既非 running 也非正常退出（state=%q exit_code=%d）：%+v",
			final.State, final.ExitCode, final)
	}

	// 证据 6：子树收尾干净，无残留进程。
	if pids := cgroupPids(cgroupDir); len(pids) != 0 {
		t.Fatalf("软限用例结束后子树仍有残留进程：%v", pids)
	}

	t.Logf("软限事实：cgroup=%s memory.max=%s memory.high=%s，high=%d（节流次数），"+
		"oom=%d oom_kill=%d；生产 guard 拉起真实 php（pid=%d，exe=%s，版本=%s）"+
		"在软限内存活并正常退出，guard.list 最终 state=%q exit_code=%d，子树无残留",
		cgroupDir, readTrimmed(filepath.Join(cgroupDir, "memory.max")),
		readTrimmed(filepath.Join(cgroupDir, "memory.high")),
		events.High, events.OOM, events.OOMKill,
		pid, softExe, php.Version, final.State, final.ExitCode)
}

// writePHPWrapper 把 php 包成「先进子树、再设软限、最后 exec 真解释器」的入口。
// 版本探测类调用（以 - 开头的参数）只透传，避免把检测命令耗在节流里。
func writePHPWrapper(t *testing.T, dir, cgroupDir, realPHP string) string {
	t.Helper()
	body := fmt.Sprintf(`#!/bin/sh
case "$1" in
  -*) exec %s "$@" ;;
esac
printf '%%s\n' "$$" > %s
if [ "$(cat %s)" = "max" ]; then
  cur=$(cat %s)
  echo $((cur + %d)) > %s
fi
exec %s "$@"
`,
		quoteShellArg(realPHP),
		quoteShellArg(filepath.Join(cgroupDir, "cgroup.procs")),
		quoteShellArg(filepath.Join(cgroupDir, "memory.high")),
		quoteShellArg(filepath.Join(cgroupDir, "memory.current")),
		cgroupSoftHeadroom,
		quoteShellArg(filepath.Join(cgroupDir, "memory.high")),
		quoteShellArg(realPHP))
	path := filepath.Join(dir, "php")
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("写入 php 包装器 %s 失败: %v", path, err)
	}
	return path
}

// readTrimmed 读取小文本文件并去空白（失败返回空串，仅用于日志）。
func readTrimmed(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// quoteShellArg 把路径单引号转义，嵌入 sh 命令时保持字面量。
func quoteShellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
