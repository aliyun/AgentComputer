package model

import (
	"fmt"
	"path"

	"github.com/aliyun/AgentComputer/confine/internal/isolationerr"
)

// 隔离网络模式取值。
const (
	// NetworkModeUnshare 创建独立 network namespace（无网络访问），为默认值。
	NetworkModeUnshare = "unshare"
	// NetworkModeShare 与宿主共享网络栈。
	NetworkModeShare      = "share"
	NetworkModeRestricted = "restricted"
)

// reservedPaths 是隔离强制隔离项已占用的路径，不可出现在 ReadonlyPaths 或
// WritablePaths 中，否则 --ro-bind / --bind 会覆盖 mandatoryBwrapArgs 中的
// --proc / --dev / --tmpfs 挂载或工作目录挂载点 /workspace，破坏隔离边界。
//
// 保留路径来源：
//   - /proc       ← mandatoryBwrapArgs --proc（全新 procfs）
//   - /dev        ← mandatoryBwrapArgs --dev（最小设备树）
//   - /tmp        ← mandatoryBwrapArgs --tmpfs（干净私有 tmpfs）
//   - /run        ← mandatoryBwrapArgs --tmpfs（干净私有 tmpfs）
//   - /workspace  ← workdir.IsolationWorkspacePath（工作目录挂载点）
var reservedPaths = map[string]string{
	"/proc":      "mandatory procfs mount",
	"/dev":       "mandatory minimal device tree",
	"/tmp":       "mandatory private tmpfs",
	"/run":       "mandatory private tmpfs",
	"/workspace": "isolation working directory mount point",
}

// Validate 对隔离配置执行静态校验，校验规则：
//   - Networks 仅接受 ""（默认，等价 unshare）/"unshare"/"share"/"restricted"，其他值报错
//   - ReadonlyPaths / WritablePaths / HiddenPaths 中的路径必须为绝对路径
//   - ReadonlyPaths / WritablePaths 不得包含保留路径（/proc、/dev、/tmp、/run、
//     /workspace），这些路径由强制隔离项或工作目录管理，配置后会覆盖强制挂载
//   - ReadonlyPaths 与 WritablePaths 不得重叠（同一路径不可同时只读与可写）
//   - HiddenPaths 与 ReadonlyPaths / WritablePaths 交集必须为空（隐藏路径不挂载）
//
// 校验失败时返回违规字段名与 IsolationSetupFailed 错误（附带具体违规路径信息），
// 供调用方报告配置错误。校验通过返回 ("", nil)。
//
// 路径比较基于 path.Clean 归一化后的精确匹配（同一路径），嵌套路径（如
// ReadonlyPaths 含 /usr、WritablePaths 含 /usr/local）在 bwrap 中是合法用法，
// 不视为重叠，避免误报。
func (c *IsolationConfig) Validate() (invalidField string, err *isolationerr.Error) {
	// 1. 校验 Networks 取值。
	switch c.Networks {
	case "", NetworkModeUnshare, NetworkModeShare, NetworkModeRestricted:
		// valid
	default:
		return "Networks", isolationerr.NewSetupFailed(
			fmt.Sprintf("invalid Networks value %q, only %q, %q or %q is accepted", c.Networks, NetworkModeUnshare, NetworkModeShare, NetworkModeRestricted))
	}

	// 2. 校验各路径均为绝对路径，并归一化。
	readonly, taskErr := cleanAbsPaths(c.ReadonlyPaths, "ReadonlyPaths")
	if taskErr != nil {
		return "ReadonlyPaths", taskErr
	}
	writable, taskErr := cleanAbsPaths(c.WritablePaths, "WritablePaths")
	if taskErr != nil {
		return "WritablePaths", taskErr
	}
	hidden, taskErr := cleanAbsPaths(c.HiddenPaths, "HiddenPaths")
	if taskErr != nil {
		return "HiddenPaths", taskErr
	}

	// 3. 保留路径校验：ReadonlyPaths 和 WritablePaths 不得包含 /proc、/dev、
	//    /tmp、/run、/workspace 等强制隔离项已占用的路径，否则 --ro-bind / --bind
	//    会覆盖 mandatoryBwrapArgs 中的 --proc / --dev / --tmpfs 挂载或工作目录
	//    挂载点，破坏隔离边界。
	for _, p := range readonly {
		if reason, ok := reservedPaths[p]; ok {
			return "ReadonlyPaths", isolationerr.NewSetupFailed(
				fmt.Sprintf("path %q is reserved (%s) and cannot be used in ReadonlyPaths", p, reason))
		}
	}
	for _, p := range writable {
		if reason, ok := reservedPaths[p]; ok {
			return "WritablePaths", isolationerr.NewSetupFailed(
				fmt.Sprintf("path %q is reserved (%s) and cannot be used in WritablePaths", p, reason))
		}
	}

	// 4. ReadonlyPaths 与 WritablePaths 不得重叠。
	readonlySet := make(map[string]struct{}, len(readonly))
	for _, p := range readonly {
		readonlySet[p] = struct{}{}
	}
	writableSet := make(map[string]struct{}, len(writable))
	for _, p := range writable {
		writableSet[p] = struct{}{}
		if _, ok := readonlySet[p]; ok {
			return "WritablePaths", isolationerr.NewSetupFailed(
				fmt.Sprintf("path %q appears in both ReadonlyPaths and WritablePaths", p))
		}
	}

	// 5. HiddenPaths 与 ReadonlyPaths / WritablePaths 交集必须为空。
	for _, p := range hidden {
		if _, ok := readonlySet[p]; ok {
			return "HiddenPaths", isolationerr.NewSetupFailed(
				fmt.Sprintf("path %q appears in both HiddenPaths and ReadonlyPaths", p))
		}
		if _, ok := writableSet[p]; ok {
			return "HiddenPaths", isolationerr.NewSetupFailed(
				fmt.Sprintf("path %q appears in both HiddenPaths and WritablePaths", p))
		}
	}

	return "", nil
}

// cleanAbsPaths 校验 paths 中每个元素均为非空绝对路径（隔离内始终为 Unix 风格
// 路径，故用 path 而非 filepath，避免 Windows 盘符语义与跨平台差异），并返回
// 归一化后的路径切片。任一路径非法时返回 IsolationSetupFailed 错误。
func cleanAbsPaths(paths []string, field string) ([]string, *isolationerr.Error) {
	cleaned := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" || !path.IsAbs(p) {
			return nil, isolationerr.NewSetupFailed(
				fmt.Sprintf("path %q in %s is not an absolute path", p, field))
		}
		cleaned = append(cleaned, path.Clean(p))
	}
	return cleaned, nil
}
