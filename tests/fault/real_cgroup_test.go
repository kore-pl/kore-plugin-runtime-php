//go:build linux

// 真实 cgroup OOM / 限额对照组（task-168）：被测对象是「生产 guard 拉起的真实
// php 子进程」，故障域是 systemd user scope 的 32 MiB cgroup 硬限额与内核
// memcg OOM killer。
//
// 结构（三进程各归其位，避免 helper 与 hog 共处 32M 的固有竞态）：
//   - systemd scope（MemoryMax=32M + MemorySwapMax=0 + OOMPolicy=continue + --collect）
//     常驻一个 1 MiB 级 sleep 占位，让 scope 在取证期间保持存在；
//   - 生产 guard（本测试进程内，位于限额外）拉起真实 php 子进程；
//   - 测试进程立刻把 php 子进程的 pid 写进 scope 的 cgroup.procs（用户会话对
//     用户 cgroup 子树有委托写权限，已实测 MOVE_OK；随后用 /proc/<pid>/cgroup
//     复核移动生效）——php 从此在 32M 限额内分配内存；
//   - OOM 组：php 脚本自解 memory_limit、把自身 oom_score_adj 提到 1000（非特权
//     进程允许自升，victim 选择由此确定：被杀的必是 hog 自己而不是 1 MiB 占位
//     sleep），再递增分配 64 MiB 块 → 内核 memcg OOM killer 真实 SIGKILL 它；
//   - 生产 guard 观测到信号死亡：guard.list crashed + exit_code=-1（Wait 回收
//   - recordExit 落盘），memory.events oom/oom_kill ≥ 1，stop 单元后零残留。
//
// 对照组：同一 32M 限额、同一生产 guard 路径，php 只做 4 MiB 分配 → 正常运行、
// 内核零 OOM（memory.events oom=0）、生产 stop 干净回收——证明「限额本身不破坏
// 正常子进程」，OOM 用例的失败归因只可能是内存压力。
//
// 替身边界（与兄弟仓 ssl 同口径）：本仓插件的协议面由 kore 内核经 UDS 驱动，
// 单测没有真实内核会话；cgroup 故障域在进程层，因此 scope 里跑的是「真实生产
// guard 拉起 + 真实宿主 php + 真实内核 memcg 限额」，不是构造注入。
//
// 门控：默认 `go test` 打印 skip 原文后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-runtime-php/internal/phpop"
)

const (
	// cgroupMemoryMax / cgroupMemorySwapMax 与任务口径一致：32 MiB 硬上限、禁 swap。
	cgroupMemoryMax     = "32M"
	cgroupMemoryMaxByte = 32 << 20
	cgroupMemorySwapMax = "0"

	// scopeUnitPrefix 是本套件创建的 transient scope 前缀。
	scopeUnitPrefix = "rphp-fault"
	// realScopeTimeout 是占位 sleep 的时长上限（清理走 systemctl stop，不靠它）。
	realScopeTimeout = 120
	// scopeSettleBudget 是等待 stop 后 scope 消失的上限。
	scopeSettleBudget = 5 * time.Second
	// scopeReadyBudget 是等待 scope 的 cgroup 目录出现（systemd 建好单元）的上限。
	scopeReadyBudget = 10 * time.Second
	// crashBudget 是等待内核 OOM 杀死 php 并被生产 guard 记录的上限。
	crashBudget = 45 * time.Second
)

// cgroupRoot 是宿主 cgroup v2 挂载点（cgroupMemoryFacts 依赖）。
const cgroupRoot = "/sys/fs/cgroup"

// hogScript 是 OOM 组的 php 入口：自解 memory_limit（CLI 可能有限制）、把自身
// oom_score_adj 提到 1000（非特权进程允许自升——victim 选择由此确定）、递增
// 分配 64 MiB 块并打标记。
const hogScript = `<?php
ini_set('memory_limit', '-1');
@file_put_contents('/proc/self/oom_score_adj', '1000');
fwrite(STDOUT, "rphp-hog up pid=" . getmypid() . "\n");
$hold = array();
for ($i = 0; $i < 16; $i++) {
    $hold[] = str_repeat('x', 64 * 1024 * 1024);
    fwrite(STDOUT, "rphp-hog chunk $i\n");
}
fwrite(STDOUT, "rphp-hog done (limit not effective)\n");
`

// lightScript 是对照组的 php 入口：只分配 4 MiB，保持存活约 15s（生产 guard.list
// 必须看到 running、生产 guard.stop 必须能干净回收）。
const lightScript = `<?php
fwrite(STDOUT, "rphp-light up pid=" . getmypid() . "\n");
$hold = str_repeat('x', 4 * 1024 * 1024);
fwrite(STDOUT, "rphp-light bytes=" . strlen($hold) . "\n");
for ($i = 0; $i < 150; $i++) {
    usleep(100000);
    fwrite(STDOUT, "rphp-light tick $i\n");
}
fwrite(STDOUT, "rphp-light exiting normally\n");
`

// scopeHandle 是一次 systemd user scope 的句柄：unit 名、真实 cgroup 路径、
// 持有 systemd-run 客户端的 cmd（t.Cleanup 负责停单元并回收客户端）。
type scopeHandle struct {
	unit   string
	cgroup string
	cmd    *exec.Cmd
}

// newScopeUnit 生成唯一的瞬时 scope 名（--collect 结束后 systemd 自动卸载）。
func newScopeUnit(kind string) string {
	return fmt.Sprintf("%s-%s-%d-%d", scopeUnitPrefix, kind, os.Getpid(), time.Now().UnixNano())
}

// startScope 启动 32M 限定的 systemd user scope：占位 sleep 让 scope 存活，
// 后续由测试进程把生产 guard 拉起的 php 子进程移动进去。
// systemctl --user show ControlGroup 拿真实 cgroup 路径，不假设 slice 布局。
func startScope(t *testing.T, kind string) scopeHandle {
	t.Helper()
	requireCgroupSupport(t)
	unit := newScopeUnit(kind)
	cmd := exec.Command("systemd-run", "--user", "--scope", "--quiet", "--collect",
		"--unit="+unit,
		"-p", "MemoryMax="+cgroupMemoryMax,
		"-p", "MemorySwapMax="+cgroupMemorySwapMax,
		"-p", "OOMPolicy=continue",
		"--", "/bin/sleep", strconv.Itoa(realScopeTimeout))
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 systemd scope 失败: %v", err)
	}
	handle := scopeHandle{unit: unit, cmd: cmd}
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "--user", "stop", unit+".scope").Run()
		_ = exec.Command("systemctl", "--user", "reset-failed", unit+".scope").Run()
		_ = cmd.Wait()
	})
	// 等 scope 单元就绪并取真实 cgroup 路径（systemd 建目录是异步的）。
	deadline := time.Now().Add(scopeReadyBudget)
	for {
		cgroup := systemctlValue(t, unit+".scope", "ControlGroup")
		if cgroup != "" {
			if _, err := os.Stat(filepath.Join(cgroupRoot, cgroup)); err == nil {
				handle.cgroup = cgroup
				return handle
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 scope cgroup 目录就绪超时（%s）：unit=%q cgroup=%q", scopeReadyBudget, unit, cgroup)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// moveIntoScope 把生产 guard 拉起的真实 php 子进程移入 32M scope：写
// cgroup.procs（用户会话对自有 cgroup 子树有委托写权限）后用 /proc/<pid>/cgroup
// 复核——移动不生效立即失败，不让用例带着「php 其实在限额外」的假设跑下去。
func moveIntoScope(t *testing.T, handle scopeHandle, pid int) {
	t.Helper()
	procsPath := filepath.Join(cgroupRoot, handle.cgroup, "cgroup.procs")
	if err := os.WriteFile(procsPath, []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
		t.Fatalf("把 php 子进程 pid=%d 移入 scope %s 失败: %v", pid, handle.cgroup, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid)); err == nil {
			if line := selfCgroupLine(string(data)); strings.HasSuffix(line, handle.cgroup) {
				return
			}
		} else if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("php 子进程 pid=%d 在移动前就消失了", pid)
		}
		if time.Now().After(deadline) {
			t.Fatalf("cgroup.procs 移动未生效：pid=%d 未进入 %s", pid, handle.cgroup)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// selfCgroupLine 取 /proc/<pid>/cgroup 的 cgroup v2 (0::) 行路径。
func selfCgroupLine(data string) string {
	for _, line := range strings.Split(data, "\n") {
		if strings.HasPrefix(line, "0::") {
			return strings.TrimPrefix(line, "0::")
		}
	}
	return ""
}

// readScopeMemoryFile 读 scope cgroup 下某个 memory 控制器文件的原文。
func readScopeMemoryFile(t *testing.T, handle scopeHandle, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cgroupRoot, handle.cgroup, name))
	if err != nil {
		t.Fatalf("读 %s 失败: %v", name, err)
	}
	return strings.TrimSpace(string(data))
}

// readScopeMemoryEvents 读 scope 的 memory.events 计数（oom / oom_kill 等）。
func readScopeMemoryEvents(t *testing.T, handle scopeHandle) map[string]int {
	t.Helper()
	events := make(map[string]int)
	for _, line := range strings.Split(readScopeMemoryFile(t, handle, "memory.events"), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if value, err := strconv.Atoi(fields[1]); err == nil {
			events[fields[0]] = value
		}
	}
	return events
}

// assertScopeLimit 断言 scope 真的吃到了 MemoryMax / MemorySwapMax（内核侧）。
func assertScopeLimit(t *testing.T, handle scopeHandle) {
	t.Helper()
	if got := readScopeMemoryFile(t, handle, "memory.max"); got != strconv.Itoa(cgroupMemoryMaxByte) {
		t.Fatalf("scope 内 memory.max=%q，期望 %d（限额未生效）", got, cgroupMemoryMaxByte)
	}
	if got := readScopeMemoryFile(t, handle, "memory.swap.max"); got != cgroupMemorySwapMax {
		t.Fatalf("scope 内 memory.swap.max=%q，期望 %q", got, cgroupMemorySwapMax)
	}
}

// stopScope 显式停掉 scope（systemctl stop 会终止占位 sleep，单元随即被
// --collect 回收）；t.Cleanup 里的 stop 幂等，二次调用无害。
func stopScope(t *testing.T, handle scopeHandle) {
	t.Helper()
	if err := exec.Command("systemctl", "--user", "stop", handle.unit+".scope").Run(); err != nil {
		t.Fatalf("停止 scope %s 失败: %v", handle.unit, err)
	}
}

// assertScopeGone 断言 stop/--collect 之后 scope 无残留：systemd LoadState=
// not-found、cgroup 目录消失、不在 list-units 全量视图里——三者任一不满足都算残留。
func assertScopeGone(t *testing.T, handle scopeHandle) {
	t.Helper()
	deadline := time.Now().Add(scopeSettleBudget)
	var (
		loadState  string
		cgroupStat error
		listed     bool
	)
	for {
		loadState = systemctlValue(t, handle.unit+".scope", "LoadState")
		_, cgroupStat = os.Stat(filepath.Join(cgroupRoot, handle.cgroup))
		listed = scopeListed(t, handle.unit)
		if loadState == "not-found" && errors.Is(cgroupStat, os.ErrNotExist) && !listed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("瞬时 scope 残留：%s.scope LoadState=%s，cgroup 目录 %s stat=%v，list-units listed=%v",
				handle.unit, loadState, handle.cgroup, cgroupStat, listed)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// systemctlValue 读取 systemd 单元属性值（--value 去掉属性名）。
func systemctlValue(t *testing.T, unit, property string) string {
	t.Helper()
	out, err := exec.Command("systemctl", "--user", "show", unit,
		"--property="+property, "--value").Output()
	if err != nil {
		t.Fatalf("systemctl --user show %s --property=%s 失败: %v", unit, property, err)
	}
	return strings.TrimSpace(string(out))
}

// scopeListed 判断 scope 是否仍出现在 systemctl 的 list-units 全量视图中。
func scopeListed(t *testing.T, unit string) bool {
	t.Helper()
	out, err := exec.Command("systemctl", "--user", "list-units", "--all",
		"--no-legend", "--plain", "--type=scope").CombinedOutput()
	if err != nil {
		t.Fatalf("枚举用户 scope 失败: %v（原文：%s）", err, lastNonEmptyLine(string(out)))
	}
	return strings.Contains(string(out), unit+".scope")
}

// requireCgroupSupport 做真实注入前的环境探测：命令、systemd 用户会话变量、
// cgroup v2，并在一个一次性 scope 上核对 MemoryMax=32M / MemorySwapMax=0
// 确实生效。任何一项不满足都打印原因并 skip，不把环境缺失伪装成通过。
func requireCgroupSupport(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"systemd-run", "systemctl"} {
		if _, err := exec.LookPath(bin); err != nil {
			skipRealFault(t, fmt.Sprintf(
				"不可用环境：PATH 中无 %s（%v）；复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- true`", bin, err))
		}
	}
	xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR"))
	dbus := strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
	if xdg == "" || dbus == "" {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：缺少 systemd 用户会话变量（XDG_RUNTIME_DIR=%q，DBUS_SESSION_BUS_ADDRESS=%q）；复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- true`", xdg, dbus))
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs("/sys/fs/cgroup", &stat); err != nil || stat.Type != 0x63677270 {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：/sys/fs/cgroup 不是 cgroup v2（err=%v，type=%#x）；本用例依赖 memory.max 与 memory.events", err, stat.Type))
	}
	probeUnit := newScopeUnit("probe")
	probe := `cgroup_path=$(sed -n 's/^0:://p' /proc/self/cgroup); cat "/sys/fs/cgroup$cgroup_path/memory.max"`
	out, err := exec.Command("systemd-run", "--user", "--scope", "--quiet", "--collect",
		"--unit="+probeUnit,
		"-p", "MemoryMax="+cgroupMemoryMax,
		"-p", "MemorySwapMax="+cgroupMemorySwapMax,
		"-p", "OOMPolicy=continue",
		"--setenv=PATH="+os.Getenv("PATH"),
		"--", "sh", "-c", probe).CombinedOutput()
	if err != nil {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：systemd-run --user --scope 预检失败（%v；原文：%s）；复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- sh -c 'cat /sys/fs/cgroup$(sed -n \"s/^0:://p\" /proc/self/cgroup)/memory.max'`",
			err, lastNonEmptyLine(string(out))))
	}
	if got := strings.TrimSpace(string(out)); got != strconv.Itoa(cgroupMemoryMaxByte) {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：瞬时 scope 内 memory.max=%q，期望 %d（限额未生效）；原文：%s",
			got, cgroupMemoryMaxByte, lastNonEmptyLine(string(out))))
	}
}

// TestRealCgroupPHPRunsUnderLimit 是对照组：同样的 32 MiB 限额、同样的生产
// guard 路径，php 只做 4 MiB 分配时必须正常运行、内核零 OOM、生产 stop 干净回收。
func TestRealCgroupPHPRunsUnderLimit(t *testing.T) {
	requireRealFault(t, "systemd user scope 32M 限额下生产 guard 跑真实 php 小内存子进程（对照组）")
	php := requirePHPInstalled(t)
	handle := startScope(t, "under-limit")
	assertScopeLimit(t, handle)

	stateRoot := t.TempDir()
	app := startGuardPHP(t, stateRoot, "fault-light", lightScript)
	// 真实 php 证据必须在子进程存活期取（stop 回收后 /proc/exe 消失）。
	requireRealPHPChild(t, php, app.PID)
	lightExe := phpExePath(app.PID)
	moveIntoScope(t, handle, app.PID)
	t.Cleanup(func() {
		if processAlive(app.PID) {
			_ = syscall.Kill(app.PID, syscall.SIGKILL)
		}
	})

	// 限额内正常运行：生产 guard.list 仍为 running，stdout 标记行持续落盘。
	current := guardList(t, stateRoot, "fault-light")
	if current.State != phpop.GuardRunning {
		t.Fatalf("限额对照组 php 子进程未保持 running（状态 %q，32M 限额可能误伤正常路径）：%+v", current.State, current)
	}
	logContent := waitLogMarker(t, current.LogPath, "rphp-light tick")
	if !strings.Contains(logContent, "rphp-light bytes=") {
		t.Fatalf("守护日志缺子进程 4 MiB 分配标记：\n%s", logContent)
	}

	// 生产 stop 干净回收（SIGTERM 即退，不走 SIGKILL 升级）。
	stopped := guardStop(t, stateRoot, "fault-light")
	if stopped.State != phpop.GuardStopped {
		t.Fatalf("对照组 stop 后状态 = %q，期望 %q: %+v", stopped.State, phpop.GuardStopped, stopped)
	}
	waitProcessReaped(t, app.PID)

	// 内核零 OOM：对照组的 memory.events 必须是 oom=0（限额没有伤到正常路径）。
	events := readScopeMemoryEvents(t, handle)
	if events["oom"] != 0 || events["oom_kill"] != 0 {
		t.Fatalf("对照组出现内核 OOM 记账（memory.events=%v）：32M 限额误伤了正常 php 子进程", events)
	}
	stopScope(t, handle)
	assertScopeGone(t, handle)

	t.Logf("对照组证据：scope=%s 内 memory.max=%d memory.swap.max=%s，生产 guard 拉起真实 php 子进程 "+
		"（pid=%d，exe=%s，版本=%s）移入限额后正常运行，memory.events oom=0，生产 stop 干净回收，scope 已回收",
		handle.unit, cgroupMemoryMaxByte, cgroupMemorySwapMax,
		app.PID, lightExe, php.Version)
}

// TestRealCgroupOOMKillsPHPChild 是真实故障用例：32 MiB 限额内，生产 guard 拉起
// 的真实 php 内存 hog 被内核 OOM killer 以 SIGKILL 终止；生产 guard 观测 crashed
// + exit_code=-1，memory.events oom/oom_kill ≥ 1，stop 后 scope 零残留。
func TestRealCgroupOOMKillsPHPChild(t *testing.T) {
	requireRealFault(t, "systemd user scope 32M 限额内真实 php 子进程被内核 OOM SIGKILL")
	php := requirePHPInstalled(t)
	handle := startScope(t, "oom")
	assertScopeLimit(t, handle)

	stateRoot := t.TempDir()
	app := startGuardPHP(t, stateRoot, "fault-hog", hogScript)
	// 真实 php 证据必须在子进程存活期取（OOM 杀死后 /proc/exe 消失）。
	requireRealPHPChild(t, php, app.PID)
	hogExe := phpExePath(app.PID)
	t.Cleanup(func() {
		if processAlive(app.PID) {
			_ = syscall.Kill(app.PID, syscall.SIGKILL)
		}
	})

	// 立刻移入 32M scope：php 从此刻起每一页内存都由真实 memcg 记账，首个
	// 64 MiB 块触顶即被内核 OOM killer 终止（victim 由 hog 自身的
	// oom_score_adj=1000 钉死，不会掷硬币选到 1 MiB 占位 sleep）。
	moveIntoScope(t, handle, app.PID)
	// 启动标记在死亡前后都会留在日志文件里（stdout 落盘面），此处补取证。
	waitLogMarker(t, app.LogPath, "rphp-hog up pid=")

	// 证据 1：内核记账，OOM 真的发生且被计为 oom_kill（ victims 由 hog 自身的
	// oom_score_adj=1000 钉死为 php 自己）。
	var events map[string]int
	deadline := time.Now().Add(crashBudget)
	for {
		events = readScopeMemoryEvents(t, handle)
		if events["oom_kill"] >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待内核 OOM 记账超时（%s）；memory.events=%v（限额未生效？）", crashBudget, events)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 证据 2：生产 guard 观测到信号死亡（crashed + exit_code=-1 + PID 归零）。
	crashed := waitGuardCrashed(t, stateRoot, "fault-hog")
	if crashed.PID != 0 {
		t.Fatalf("crashed 后 PID 应归零，实际 %d: %+v", crashed.PID, crashed)
	}
	if !strings.Contains(crashed.LastError, "退出码 -1") {
		t.Fatalf("crashed 的 last_error 不可读：%q", crashed.LastError)
	}

	// 证据 3：生产 Wait 回收，不留僵尸进程。
	waitProcessReaped(t, app.PID)

	// 可读诊断与 scope 零残留。
	diagnosis := fmt.Sprintf(
		"helper: cgroup OOM：php 子进程 pid=%d 被内核 OOM killer 以 SIGKILL 终止（memory.events oom=%d oom_kill=%d），生产 guard 观测 crashed（exit_code=-1）",
		app.PID, events["oom"], events["oom_kill"])
	t.Logf("%s；scope=%s 内 memory.max=%d memory.swap.max=%s，php=%s（exe=%s），守护日志尾部=%q，stop 后 scope 零残留",
		diagnosis, handle.unit, cgroupMemoryMaxByte, cgroupMemorySwapMax,
		php.Version, hogExe, lastNonEmptyLine(logTail(t, app.LogPath)))
	stopScope(t, handle)
	assertScopeGone(t, handle)
}

// logTail 读守护日志尾部（OOM 用例的可读性证据，失败不打断主断言）。
func logTail(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	text := string(data)
	if len(text) > 400 {
		return text[len(text)-400:]
	}
	return text
}
