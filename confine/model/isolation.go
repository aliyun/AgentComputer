package model

// IsolationConfig 描述一次隔离执行的约束，字段命名遵循阿里云 OpenAPI PascalCase
// 风格，因此同一份 JSON 既可作为 --config 的取值，也可与远程下发的隔离配置互换。
type IsolationConfig struct {
	Networks      string   `json:"Networks,omitempty"`      // "unshare"（默认） | "share" | "restricted"
	ReadonlyPaths []string `json:"ReadonlyPaths,omitempty"` // 只读挂载路径
	WritablePaths []string `json:"WritablePaths,omitempty"` // 读写挂载路径
	HiddenPaths   []string `json:"HiddenPaths,omitempty"`   // 隔离内不可见的路径
}
