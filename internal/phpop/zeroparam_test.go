package phpop

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// zeroParamRecordingExecutor 复用仓内既有 fake（stubExecutor）的固定结果，
// 只额外记录执行面是否被真正调用。它全部返回内存中的假数据：
// 不探测 PATH、不读文件、不执行命令、不碰 root，符合 A1 的 fake-level 替身口径。
type zeroParamRecordingExecutor struct {
	stubExecutor
	versionsCalls int
	pathsCalls    int
}

func (e *zeroParamRecordingExecutor) Versions() (VersionsResult, error) {
	e.versionsCalls++
	return e.versions, e.err
}

func (e *zeroParamRecordingExecutor) Paths() (PathsResult, error) {
	e.pathsCalls++
	return e.paths, e.err
}

// TestVersionsPathsZeroParam 证明本插件真正零参数的方法在 in-process Call()
// 下不返回 E_INVALID，且确实走到了执行面。
//
// 诚实说明：runtime-php 是只读的运行时检测插件，info.json 声明的 5 个方法
// （versions / info / projects / doctor / paths）全部是 system:read，并不存在
// "写操作"。因此本用例不猜测一个用户没要求的写目标（避免 UX 事故），而是针对
// 本插件唯二真正零参数的方法：versionsParams、pathsParams 均为 struct{}。
// 协议层要求 params 必须是 JSON 对象，故线上"零参数"在 wire 上表示为 `{}`，
// 这是本插件最贴合真实调用的零参数入参。
//
// 断言两条：①执行面被 fake 记录到（证明没在参数校验处被 E_INVALID 挡住）；
// ②结果不是 E_INVALID（fake 未注入故障，实际返回成功，属允许集合的严格子集）。
func TestVersionsPathsZeroParam(t *testing.T) {
	exec := &zeroParamRecordingExecutor{
		stubExecutor: stubExecutor{
			versions: VersionsResult{Versions: []PHPVersion{}},
			paths:    PathsResult{},
		},
	}

	for _, method := range []string{"runtime-php.versions", "runtime-php.paths"} {
		t.Run(method, func(t *testing.T) {
			raw, perr := Call(method, json.RawMessage(`{}`), "", exec)
			if perr != nil {
				// G-33 A1 的唯一硬判据：写/调用零参数不得返回 E_INVALID。
				// 成功之外的降级码（E_NEED_ROOT / E_UNAVAILABLE / E_CONFIRM_REQUIRED / 等）
				// 均允许；SDK v0.1.3 未定义部分降级码常量，故只排除 E_INVALID 一项。
				if perr.Code == pluginapi.E_INVALID {
					t.Fatalf("%s 零参数调用返回了 E_INVALID: %s", method, perr.Message)
				}
				t.Logf("%s 零参数降级为允许的 %s: %s", method, perr.Code, perr.Message)
				return
			}
			if len(raw) == 0 || !strings.HasPrefix(string(raw), "{") {
				t.Fatalf("%s 未返回结构化结果: %s", method, raw)
			}
		})
	}

	// 执行面真到达：两个零参数方法各被 fake 记录一次调用。
	if exec.versionsCalls != 1 {
		t.Fatalf("versions 执行面调用次数=%d，期望 1（证明零参数走到了执行面）", exec.versionsCalls)
	}
	if exec.pathsCalls != 1 {
		t.Fatalf("paths 执行面调用次数=%d，期望 1（证明零参数走到了执行面）", exec.pathsCalls)
	}
}
