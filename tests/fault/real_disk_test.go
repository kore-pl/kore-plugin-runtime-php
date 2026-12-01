//go:build linux

// 真实 ENOSPC 用例（task-168）：64 KiB tmpfs（内核限额）打本插件两类自有落盘面：
//   - 状态写：runtime-php.use 的默认版本钉住（default-version.json 原子写）与
//     guard.add 的应用注册表（apps.json 原子写）→ 协议错误 E_INTERNAL，
//     message 含内核 errno 原文 "no space left on device"；
//   - stdout 落盘面：guard.start 打开「子进程 stdout/stderr 追加日志」（guard.log，
//     systemGuardIO.Spawn 的 Stdout/Stderr 目标）失败 → 结果 Failed=1 且
//     app.error 可读、不拉起任何 php 子进程、不落运行态。
//
// 挂 tmpfs 需要 CAP_SYS_ADMIN，因此父用例用 `unshare -rm` 复跑本测试二进制、
// 只执行子用例（与兄弟仓 backup 同一机制）；父进程先做环境探测（同一命名空间
// 里挂 64 KiB tmpfs 后写 512 KiB 必须拿到内核 ENOSPC），子用例里的断言全是
// 硬失败（不 skip），避免「子进程 skip、父进程 exit 0」的假通过。
//
// 门控：默认 `go test` 打印 skip 原文后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pengtang1024/kore-plugin-runtime-php/internal/phpop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realENOSPCChildStateEnv / realENOSPCChildLogEnv 把「已挂 64 KiB tmpfs 的目录」
	// 传达给复用的测试二进制（两个子用例各一个面）。
	realENOSPCChildStateEnv = "KORE_RPHP_ENOSPC_STATE_DIR"
	realENOSPCChildLogEnv   = "KORE_RPHP_ENOSPC_LOG_DIR"

	// realENOSPCTmpfsSize 是 tmpfs 容量：放得下目录项与 apps.json（约 1 KiB），
	// 任何一页以上的数据写入都 ENOSPC。
	realENOSPCTmpfsSize = "64k"

	// realENOSPCProbeBytes 是控制组与探测的字节数（512 KiB ≫ 64 KiB 限额）。
	realENOSPCProbeBytes = 512 << 10
)

// TestRealENOSPCStateWrite 真实 ENOSPC 打状态写面：钉住与注册表原子写失败
// 且协议错误可读（E_INTERNAL + 内核 errno 原文），只读方法不受影响。
func TestRealENOSPCStateWrite(t *testing.T) {
	requireRealFault(t, "64 KiB tmpfs 打满插件状态写（use 钉住 + guard.add 注册表）")
	runENOSPCChild(t, realENOSPCChildStateEnv, "^TestRealENOSPCStateWriteChild$")
}

// TestRealENOSPCGuardLog 真实 ENOSPC 打 stdout 落盘面：guard.start 打开子进程
// stdout/stderr 追加日志失败，结果逐条可读且零 php 进程、零运行态残留。
func TestRealENOSPCGuardLog(t *testing.T) {
	requireRealFault(t, "64 KiB tmpfs 打满子进程 stdout/stderr 追加日志（guard.start 日志面）")
	runENOSPCChild(t, realENOSPCChildLogEnv, "^TestRealENOSPCGuardLogChild$")
}

// runENOSPCChild 是两个 ENOSPC 用例共用的父进程编排：环境探测 + 命名空间内复跑
// 本测试二进制只跑指定子用例，并核对子用例没有以 skip 混过。
func runENOSPCChild(t *testing.T, childEnv, childPattern string) {
	t.Helper()
	requireRealFault(t, "64 KiB tmpfs 真实内核 ENOSPC")
	unshare := requireBin(t, "unshare", "复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=512'`")
	sh := requireBin(t, "sh", "复现命令 `sh -c 'dd if=/dev/zero of=/dev/full bs=1024 count=1'`")
	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试二进制失败：%v", err)
	}
	dir := t.TempDir()

	// 环境探测：同一命名空间里挂 64 KiB tmpfs 并写 512 KiB，必须拿到内核 ENOSPC。
	// 不具备 user namespace / tmpfs 限额的宿主在这里 skip，并打印复现命令与原文。
	probe := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
dd if=/dev/zero of="$1/probe.bin" bs=1024 count=512
status=$?
rm -f "$1/probe.bin"
exit $status`
	probeOut, probeErr := exec.Command(unshare, "-rm", sh, "-c", probe, "sh", dir).CombinedOutput()
	if probeErr == nil || !strings.Contains(string(probeOut), "No space left on device") {
		skipRealFault(t, "不可用环境：user+mount 命名空间或 tmpfs 限额不可用（退出："+
			lastNonEmptyLine(errText(probeErr))+"；原文："+lastNonEmptyLine(string(probeOut))+
			"）；复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=512'`")
	}

	// 子用例：同一二进制在新命名空间内只跑本用例，断言落在生产路径上。
	child := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
exec "$2" -test.run="$3" -test.v -test.timeout=120s`
	cmd := exec.Command(unshare, "-rm", sh, "-c", child, "sh", dir, binary, childPattern)
	cmd.Env = append(os.Environ(), realFaultGate+"=1", childEnv+"="+dir)
	childOut, childErr := cmd.CombinedOutput()
	if childErr != nil {
		t.Fatalf("真实 ENOSPC 子用例失败（退出 %v）：\n%s", childErr, childOut)
	}
	if !strings.Contains(string(childOut), "真实 ENOSPC 证据") {
		t.Fatalf("子用例退出 0 但没有 ENOSPC 证据标记（skip 不等于通过）：\n%s", childOut)
	}
	for _, line := range strings.Split(string(childOut), "\n") {
		if strings.Contains(line, "真实 ENOSPC 证据") {
			t.Logf("子用例证据：%s", strings.TrimSpace(line))
		}
	}
	t.Logf("真实 ENOSPC 父进程核对：子用例在 unshare -rm 命名空间内 exit 0 且带证据标记；末行：%s",
		lastNonEmptyLine(string(childOut)))
}

// requireFullTmpfs 是子用例共用的满盘夹具：核对 64 KiB 限额生效、控制组写入
// ENOSPC，然后把剩余空间填满并确认任何新文件写入都 ENOSPC。
func requireFullTmpfs(t *testing.T, dir string) {
	t.Helper()

	// 证据 0：目录容量确实是 64 KiB（tmpfs 限额已生效，不是普通目录）。
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		t.Fatalf("statfs %s 失败：%v", dir, err)
	}
	totalBytes := stat.Blocks * uint64(stat.Bsize)
	if totalBytes == 0 || totalBytes > 128<<10 {
		t.Fatalf("目录容量 = %d 字节，期望 ≤128 KiB 的 tmpfs 限额（限额未生效）", totalBytes)
	}

	// 证据 1：控制组——内核对本目录的 512 KiB 写入真的返回 ENOSPC。
	probePath := filepath.Join(dir, "kernel-probe.bin")
	probeErr := os.WriteFile(probePath, make([]byte, realENOSPCProbeBytes), 0o600)
	_ = os.Remove(probePath)
	if !errors.Is(probeErr, syscall.ENOSPC) {
		t.Fatalf("控制组：写 %d 字节未返回 ENOSPC，而是 %v", realENOSPCProbeBytes, probeErr)
	}
}

// fillUntilFull 把剩余空间填满（页级 4 KiB 打满后逐级降档到 1 字节），并断言
// 此后任何新文件写入都返回 ENOSPC。返回填满后的控制组验证结果。
func fillUntilFull(t *testing.T, dir string) {
	t.Helper()
	fillerPath := filepath.Join(dir, "rphp-filler.bin")
	file, err := os.Create(fillerPath)
	if err != nil {
		t.Fatalf("创建填充文件失败：%v", err)
	}
	defer func() { _ = file.Close() }()
	chunk := make([]byte, 4096)
	for {
		if _, err := file.Write(chunk); err != nil {
			if errors.Is(err, syscall.ENOSPC) {
				break
			}
			t.Fatalf("填充遇到非 ENOSPC 错误：%v", err)
		}
	}
	// 页级打满后，当前页可能还剩零头：逐级降档写到位。
	for _, size := range []int{512, 64, 1} {
		small := make([]byte, size)
		for {
			if _, err := file.Write(small); err != nil {
				if errors.Is(err, syscall.ENOSPC) {
					break
				}
				t.Fatalf("降档填充遇到非 ENOSPC 错误：%v", err)
			}
		}
	}
	// 控制组：满盘后任何新文件的创建+写入都必须 ENOSPC（不是权限/路径问题）。
	for attempt := 0; attempt < 3; attempt++ {
		controlPath := filepath.Join(dir, fmt.Sprintf("rphp-control-%d.bin", attempt))
		controlErr := os.WriteFile(controlPath, make([]byte, 64), 0o600)
		_ = os.Remove(controlPath)
		if errors.Is(controlErr, syscall.ENOSPC) {
			return
		}
		// 元数据仍有零头（例如单文件 inode 未计入页限额）：继续降档补填。
		tiny := make([]byte, 1)
		for {
			if _, err := file.Write(tiny); err != nil {
				if errors.Is(err, syscall.ENOSPC) {
					break
				}
				t.Fatalf("补填遇到非 ENOSPC 错误：%v", err)
			}
		}
	}
	controlPath := filepath.Join(dir, "rphp-control-final.bin")
	controlErr := os.WriteFile(controlPath, make([]byte, 64), 0o600)
	_ = os.Remove(controlPath)
	if !errors.Is(controlErr, syscall.ENOSPC) {
		t.Fatalf("填满后 64 字节新文件写入仍未返回 ENOSPC（而是 %v）：限额未生效", controlErr)
	}
}

// requireENOSPCStateWrite 是状态写面的子用例：满盘 tmpfs 上走生产 use / guard.add，
// 断言内核 ENOSPC 被读成可读协议错误，且只读方法不受影响。
// 前置（脚本/目录）必须在填满之前准备好：64 KiB 限额里它们占的空间是预算的一部分。
func requireENOSPCStateWrite(t *testing.T, stateRoot string) {
	t.Helper()
	requireFullTmpfs(t, stateRoot)
	php := requirePHPInstalled(t)
	appDir := filepath.Join(stateRoot, "fault-app")
	if err := os.MkdirAll(appDir, 0o750); err != nil {
		t.Fatalf("创建应用目录失败：%v", err)
	}
	script := filepath.Join(appDir, "entry.php")
	if err := os.WriteFile(script, []byte("<?php echo \"ok\";\n"), 0o644); err != nil {
		t.Fatalf("写入口脚本失败：%v", err)
	}

	// 真实满盘：剩余空间全部吃掉，任何新文件写入 ENOSPC。
	fillUntilFull(t, stateRoot)

	// 证据 2：只读方法不受磁盘满影响（versions 正常返回）——故障面只在写路径。
	raw, verr := phpop.Call("runtime-php.versions", json.RawMessage(`{}`), stateRoot, nil)
	var versions phpop.VersionsResult
	versionsCount := 0
	if verr == nil && json.Unmarshal(raw, &versions) == nil {
		versionsCount = versions.Count
	}
	if versionsCount == 0 {
		t.Fatalf("满盘时只读 versions 应正常返回（host php=%s），实际无法取得 count：err=%v raw=%s",
			php.Version, verr, raw)
	}

	// 证据 3：状态写面 ①——use 的钉住原子写 ENOSPC → E_INTERNAL + 内核 errno 原文。
	params := fmt.Sprintf(`{"version":%s}`, guardJSONString(php.Version))
	_, perr := phpop.Call("runtime-php.use", json.RawMessage(params), stateRoot, nil)
	requireENOSPCFailure(t, "runtime-php.use", perr, "保存默认版本失败")
	if _, statErr := os.Stat(filepath.Join(stateRoot, phpop.PinFileName)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("钉住文件不应被写出来（半成品）：stat=%v", statErr)
	}

	// 证据 4：状态写面 ②——guard.add 的注册表原子写 ENOSPC → E_INTERNAL + errno 原文。
	addParams := fmt.Sprintf(`{"name":"fault-app","dir":%s,"script":%s}`,
		guardJSONString(appDir), guardJSONString(script))
	_, addErr := phpop.Call("runtime-php.guard.add", json.RawMessage(addParams), stateRoot, nil)
	requireENOSPCFailure(t, "runtime-php.guard.add", addErr, "守护操作失败")

	t.Logf("真实 ENOSPC 证据：tmpfs 容量 %d B；控制组 %d B 写入 → ENOSPC；满盘后 use 返回 %s（%q）、"+
		"guard.add 返回 %s（%q），两者均含内核 errno 原文；只读 versions 不受影响（count=%d）；钉住文件零半成品",
		64<<10, realENOSPCProbeBytes, perr.Code, perr.Message, addErr.Code, addErr.Message, versionsCount)
}

// requireENOSPCGuardLog 是 stdout 落盘面的子用例：apps.json 先落（占少量空间），
// 填满后 guard.start 打开子进程 stdout/stderr 追加日志失败，逐条可读且零拉起。
func requireENOSPCGuardLog(t *testing.T, stateRoot string) {
	t.Helper()
	php := requirePHPInstalled(t)
	appDir := filepath.Join(stateRoot, "fault-app")
	if err := os.MkdirAll(appDir, 0o750); err != nil {
		t.Fatalf("创建应用目录失败：%v", err)
	}
	script := filepath.Join(appDir, "entry.php")
	if err := os.WriteFile(script, []byte("<?php fwrite(STDOUT, \"rphp-log up\\n\"); sleep(30);\n"), 0o644); err != nil {
		t.Fatalf("写入口脚本失败：%v", err)
	}

	// 注册表先落（约 1 KiB，64 KiB 限额内成功），它也是后续 guard.start 的前置。
	addParams := fmt.Sprintf(`{"name":"fault-app","dir":%s,"script":%s}`,
		guardJSONString(appDir), guardJSONString(script))
	_, addPerr := phpop.Call("runtime-php.guard.add", json.RawMessage(addParams), stateRoot, nil)
	if addPerr != nil {
		t.Fatalf("满盘前 guard.add 应成功（%s: %s）", addPerr.Code, addPerr.Message)
	}

	// 真实满盘：剩余空间全部吃掉，任何新文件写入 ENOSPC。
	requireFullTmpfs(t, stateRoot)
	fillUntilFull(t, stateRoot)

	// 证据 2：guard.start 打开 stdout/stderr 追加日志失败——逐条可读、不拉起子进程。
	raw, perr := phpop.Call("runtime-php.guard.start", json.RawMessage(`{"names":["fault-app"]}`), stateRoot, nil)
	if perr != nil {
		t.Fatalf("guard.start 应按「部分失败」返回结果而不是整次协议错误（%s: %s）", perr.Code, perr.Message)
	}
	var result phpop.GuardActionResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("guard.start 结果不可解析（%v）：%s", err, raw)
	}
	if result.Failed != 1 || len(result.Apps) != 1 {
		t.Fatalf("guard.start 结果应 Failed=1：raw=%s", raw)
	}
	app := result.Apps[0]
	if !strings.Contains(app.Error, "no space left on device") {
		t.Fatalf("guard.start 的应用级错误未含内核 ENOSPC 原文：%q", app.Error)
	}
	if app.State == phpop.GuardRunning || app.PID != 0 {
		t.Fatalf("日志面打开失败时不应有 php 子进程被拉起（state=%q pid=%d）： %+v", app.State, app.PID, app)
	}
	if app.State != phpop.GuardStopped {
		t.Fatalf("日志面失败后应用应为 stopped（无运行态残留），实际 %q: %+v", app.State, app)
	}

	// 证据 3：stdout 落盘面零写入——日志文件不存在或为空（无启动头、无子进程 stdout）。
	// 满盘 tmpfs 上 open(O_CREATE) 可能成功（目录项不占数据页），启动头的写入必然
	// 拿不到数据页而 ENOSPC；无论哪种形态，php 子进程的输出都不得出现。
	data, readErr := os.ReadFile(app.LogPath)
	if readErr == nil && len(data) != 0 {
		t.Fatalf("stdout/stderr 追加日志应有零写入（无启动头、无子进程输出），实际 %d 字节：%q",
			len(data), string(data))
	}
	if readErr == nil {
		t.Logf("日志文件被 open(O_CREATE) 创建为空文件（目录项不占数据页），启动头写入已 ENOSPC——可接受形态")
	}

	t.Logf("真实 ENOSPC 证据：tmpfs 容量 %d B；apps.json 先落成功后满盘；guard.start 返回 Failed=1，"+
		"app.error=%q（含内核 errno 原文），php=%s 零拉起、运行态零残留、日志面零写入",
		64<<10, app.Error, php.Version)
}

// requireENOSPCFailure 断言一次调用拿到 E_INTERNAL、message 含生产上下文与内核 errno 原文。
func requireENOSPCFailure(t *testing.T, method string, perr *pluginapi.Error, contextHint string) {
	t.Helper()
	if perr == nil {
		t.Fatalf("%s 在满盘 tmpfs 上静默成功（写失败被吞）", method)
	}
	if perr.Code != pluginapi.E_INTERNAL {
		t.Fatalf("%s 错误码 = %q，期望 %q（message=%q）", method, perr.Code, pluginapi.E_INTERNAL, perr.Message)
	}
	if !strings.Contains(perr.Message, contextHint) {
		t.Fatalf("%s 错误信息缺少生产上下文 %q：%q", method, contextHint, perr.Message)
	}
	if !strings.Contains(perr.Message, "no space left on device") {
		t.Fatalf("%s 错误信息未含内核 ENOSPC 原文：%q（context=%q）", method, perr.Message, contextHint)
	}
}

// errText 把 error 压成一行，nil 时返回 "nil"（skip 证据不丢）。
func errText(err error) string {
	if err == nil {
		return "nil"
	}
	return strings.Join(strings.Fields(err.Error()), " ")
}

// TestRealENOSPCStateWriteChild 是命名空间内的状态写子用例。
func TestRealENOSPCStateWriteChild(t *testing.T) {
	requireRealFault(t, "64 KiB tmpfs 打满插件状态写（子用例）")
	dir := os.Getenv(realENOSPCChildStateEnv)
	if dir == "" {
		skipRealFault(t, "该子用例只由父用例 TestRealENOSPCStateWrite 以 unshare -rm 命名空间拉起；"+
			"直接验收请运行 KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...")
	}
	requireENOSPCStateWrite(t, dir)
}

// TestRealENOSPCGuardLogChild 是命名空间内的 stdout 落盘面子用例。
func TestRealENOSPCGuardLogChild(t *testing.T) {
	requireRealFault(t, "64 KiB tmpfs 打满子进程 stdout/stderr 追加日志（子用例）")
	dir := os.Getenv(realENOSPCChildLogEnv)
	if dir == "" {
		skipRealFault(t, "该子用例只由父用例 TestRealENOSPCGuardLog 以 unshare -rm 命名空间拉起；"+
			"直接验收请运行 KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...")
	}
	requireENOSPCGuardLog(t, dir)
}
