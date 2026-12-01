//go:build linux

// 真实慢子进程 + 生产停止预算用例（task-168）：被守护的真实 php 子进程显式
// 忽略 SIGTERM（pcntl SIG_IGN），生产 guard.stop 先送 SIGTERM 并等满生产预算
// GuardStopTimeout（internal/phpop 硬常量 5s）后仍未退出，再升级 SIGKILL。
// 断言：
//  1. 预算被真实耗尽：guard.stop 耗时 ≥ GuardStopTimeout（SIGTERM 等待打满）
//     且远小于子进程 30s 自然退出——慢的是子进程对停止信号的响应，不是等它退完；
//  2. 生产结果可读：应用 Hint 带「已强制结束」，状态落盘 stopped；
//  3. 进程确实死于升级 SIGKILL 并被生产 Wait 回收（kill(pid,0)=ESRCH）；
//  4. 子进程 stdout 落在守护日志（真实 php 运行现场）。
//
// 说明：本仓把「超时」故障物化为「子进程对停止信号无响应 → 生产停止预算到点
// 升级 SIGKILL」——这是生产路径里唯一由真实慢子进程触发的硬预算面；方法级
// 「调用超时 → E_UPSTREAM」的文案映射仍由既有合成矩阵覆盖（两套证据互补，
// pending 清单按残留合成如实登记）。方法级 osRunner 预算（CommandTimeout）
// 只作用于固定 argv 的 `php -v/-m/-i/--ini`，公开端无法注入慢命令，见验收报告。
//
// 门控：默认 `go test` 打印 skip 原文后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-runtime-php/internal/phpop"
)

// realSlowStopScript 是忽略 SIGTERM 的真实 php 子进程：每 100ms 调度一次信号
// 分发（保证 SIG_IGN 生效），自然上限 30s——生产预算 5s 必须先到点升级。
const realSlowStopScript = `<?php
pcntl_signal(SIGTERM, SIG_IGN);
fwrite(STDOUT, "rphp-slowstop up pid=" . getmypid() . "\n");
for ($i = 0; $i < 300; $i++) {
    usleep(100000);
    pcntl_signal_dispatch();
    if ($i % 10 === 0) {
        fwrite(STDOUT, "rphp-slowstop tick $i\n");
    }
}
fwrite(STDOUT, "rphp-slowstop exiting normally\n");
`

// realTimeoutElapsedLimit 是耗时的硬上界：GuardStopTimeout + GuardKillTimeout +
// 轮询/回收余量。若慢子进程没被预算升级而是等自然退出（30s），这里必然失败。
const realTimeoutElapsedLimit = phpop.GuardStopTimeout + phpop.GuardKillTimeout + 3*time.Second

// TestRealSlowPHPChildStopBudget 真实慢 php 子进程被生产停止预算终止。
func TestRealSlowPHPChildStopBudget(t *testing.T) {
	requireRealFault(t, "真实慢停 php 子进程 + 生产停止预算（SIGTERM 5s 不退 → SIGKILL 升级）")
	php := requirePHPInstalled(t)
	requirePHPExtension(t, php, "pcntl")

	stateRoot := t.TempDir()
	app := startGuardPHP(t, stateRoot, "fault-slowstop", realSlowStopScript)
	pid := app.PID
	defer func() {
		if processAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}()

	// 前置证据：真实 php 子进程在跑，且 stdout 落在守护日志。
	requireRealPHPChild(t, php, pid)
	slowExe := phpExePath(pid)
	waitLogMarker(t, app.LogPath, "rphp-slowstop up pid=")

	// 真实注入：生产 guard.stop 对忽略 SIGTERM 的慢子进程走完整预算升级。
	started := time.Now()
	stopped := guardStop(t, stateRoot, "fault-slowstop")
	elapsed := time.Since(started)

	// 证据 1：预算真实耗尽（≥ GuardStopTimeout），且远小于 30s 自然退出。
	if elapsed < phpop.GuardStopTimeout {
		t.Fatalf("guard.stop 耗时 %s 短于生产停止预算 %s：慢子进程未把预算耗尽（SIGTERM 可能没送达）",
			elapsed.Round(time.Millisecond), phpop.GuardStopTimeout)
	}
	if elapsed >= realTimeoutElapsedLimit {
		t.Fatalf("guard.stop 耗时 %s ≥ 上界 %s：预算升级未生效（可能等到了子进程自然退出）",
			elapsed.Round(time.Millisecond), realTimeoutElapsedLimit)
	}

	// 证据 2：生产结果可读——「已强制结束」只在 SIGTERM 等待超时的升级分支出现。
	if stopped.State != phpop.GuardStopped {
		t.Fatalf("停止后状态 = %q，期望 %q: %+v", stopped.State, phpop.GuardStopped, stopped)
	}
	if !strings.Contains(stopped.Hint, "已强制结束") {
		t.Fatalf("guard.stop 未走「正常停止未响应 → 强制结束」分支：hint=%q", stopped.Hint)
	}
	if stopped.PID != 0 {
		t.Fatalf("停止后 PID 应归零，实际 %d: %+v", stopped.PID, stopped)
	}

	// 证据 3：升级 SIGKILL 杀死了子进程，生产 Wait 回收（ESRCH）。
	waitProcessReaped(t, pid)

	t.Logf("真实超时证据：生产 guard 拉起真实 php 子进程 pid=%d（exe=%s，版本=%s）忽略 SIGTERM，"+
		"guard.stop 等满生产停止预算 %s 后升级 SIGKILL，耗时 %s（≥%s 且 <%s），"+
		"结果 stopped + hint=%q，进程被回收（kill(pid,0)=ESRCH）",
		pid, slowExe, php.Version, phpop.GuardStopTimeout,
		elapsed.Round(time.Millisecond), phpop.GuardStopTimeout, realTimeoutElapsedLimit, stopped.Hint)
}
