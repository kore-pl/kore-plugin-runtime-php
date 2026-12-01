//go:build linux

// 真实 SIGKILL 用例（task-168）：生产 guard 拉起真实 php 子进程
// （Runtime.ResolveBin 解析宿主 php + 真实 .php 入口脚本），测试进程对它送
// 真实的 kill -9。断言全部落在内核事实与生产可观测面上：
//  1. 子进程是真实 php（/proc/<pid>/exe 链到 php 二进制；stdout 标记行落在
//     插件自有的守护日志面）；
//  2. kill -9 真实送达（syscall.Kill 返回 nil），进程被内核杀死并由生产
//     Wait 回收（kill(pid,0)=ESRCH，不留僵尸）；
//  3. 生产面可见：guard.list 从 running 变为 crashed、exit_code=-1（信号死亡）、
//     PID 归零、last_error 可读；
//  4. 死亡现场保留：守护日志里子进程的 stdout 行完整可读。
//
// 门控：默认 `go test` 打印 skip 原文后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"os"
	"strings"
	"syscall"
	"testing"
)

// processAlive 报告进程是否仍存在（kill(pid,0) 可达即存在，僵尸也算存在——
// 是否被回收以 ESRCH 为准）。
func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// realVictimScript 是被守护的真实 php 子进程：每 100ms 向 stdout 打一行标记，
// 自然上限 60s——kill -9 必须在自然退出之前真实命中。
const realVictimScript = `<?php
fwrite(STDOUT, "rphp-victim up pid=" . getmypid() . "\n");
for ($i = 0; $i < 600; $i++) {
    usleep(100000);
    fwrite(STDOUT, "rphp-victim tick $i\n");
}
fwrite(STDOUT, "rphp-victim exiting normally\n");
`

// TestRealGuardPHPChildSIGKILL 生产 guard 拉起真实 php 子进程后外部 kill -9：
// 内核信号死亡 + 生产回收 + crashed 状态落盘，三面证据齐全。
func TestRealGuardPHPChildSIGKILL(t *testing.T) {
	requireRealFault(t, "生产 guard 拉起真实 php 子进程后外部 kill -9")
	php := requirePHPInstalled(t)

	stateRoot := t.TempDir()
	app := startGuardPHP(t, stateRoot, "fault-victim", realVictimScript)
	pid := app.PID
	defer func() {
		if processAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}()

	// 证据 1：子进程是真实 php（内核 /proc 事实），且 stdout 真实落到守护日志。
	requireRealPHPChild(t, php, pid)
	victimExe := phpExePath(pid)
	waitLogMarker(t, app.LogPath, "rphp-victim up pid=")
	// 第一条 tick 行证明 stdout 落盘面持续可写（不只是启动瞬间的第一行）。
	waitLogMarker(t, app.LogPath, "rphp-victim tick 0")

	// 证据 2：真实 kill -9 送达（不是构造注入）：syscall.Kill 返回 nil。
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill -9 未送达真实 php 子进程 pid=%d: %v", pid, err)
	}

	// 证据 3：生产 guard 观测到信号死亡：crashed + exit_code=-1 + PID 归零。
	crashed := waitGuardCrashed(t, stateRoot, "fault-victim")
	if crashed.ExitCode != -1 {
		t.Fatalf("信号死亡的 exit_code = %d，期望 -1（生产 Wait 把 SIGKILL 记成信号死亡）：%+v", crashed.ExitCode, crashed)
	}
	if crashed.PID != 0 {
		t.Fatalf("crashed 后 PID 应归零，实际 %d: %+v", crashed.PID, crashed)
	}
	if !strings.Contains(crashed.LastError, "退出码 -1") {
		t.Fatalf("crashed 的 last_error 不可读：%q", crashed.LastError)
	}

	// 证据 4：生产 Wait 回收，不留僵尸进程（kill(pid,0)=ESRCH）。
	waitProcessReaped(t, pid)

	// 证据 5：死亡现场保留——日志里 php 子进程的 stdout 行完整可读。
	final, err := os.ReadFile(app.LogPath)
	if err != nil {
		t.Fatalf("读取守护日志失败: %v", err)
	}
	if !strings.Contains(string(final), "rphp-victim up pid=") {
		t.Fatalf("守护日志丢失子进程 stdout 现场：\n%s", final)
	}

	t.Logf("真实 SIGKILL 证据：生产 guard 拉起真实 php 子进程 pid=%d（exe=%s，版本=%s），"+
		"外部 kill -9 送达后内核终止、生产 Wait 回收（kill(pid,0)=ESRCH），"+
		"guard.list 观测 crashed（exit_code=-1，last_error=%q），日志保留子进程 stdout 现场（%d 字节）",
		pid, victimExe, php.Version, crashed.LastError, len(final))
}
