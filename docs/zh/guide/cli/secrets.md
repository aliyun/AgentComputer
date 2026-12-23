# 使用 agc 管理 Secrets

`agc secrets` 管理实例 Secrets。list/get **仅返回元数据**，没有回读原值命令。使用支持 Secrets 的服务和 CLI，[连接配置](/zh/guide/cli/overview)与其他命令相同。管理先检查 `secrets` 能力；缺失、禁用、不支持是错误，不是空库。

## 命令

```bash
agc secrets list
agc secrets get demo-signing-key
agc secrets create demo-signing-key --description '临时签名演示'
agc secrets create demo-multiline-key --value-file ./protected-key.txt
agc secrets update demo-signing-key --description '临时演示，已轮换'
agc secrets update demo-signing-key
agc secrets update demo-signing-key --value-stdin < ./protected-new-key.txt
agc secrets delete demo-signing-key
```

名称不可变，为匹配 `[a-z][a-z0-9_-]{0,127}` 的小写 ASCII。值 1–8192 UTF-8 字节且无 NUL，说明最多 1024 UTF-8 字节、不能含秘密。实例最多 1000 条。完整规则见 [API](/zh/guide/api/secrets)。

## 安全输入值

- **create 无显式来源：** TTY 无回显输入；非交互必须选择 `--value-file` 或 `--value-stdin`。
- **update 仅有 description：** 只修改说明，不提示输入值；`--description ''` 清空说明。
- **update 无修改参数：** TTY 提示替换值；非交互报错。
- **`--value-file PATH`：** 读取**客户端**受保护文件，不是服务端路径。
- **`--value-stdin`：** 读取标准输入。文件/stdin 完整保留字节（含末尾换行）；TTY 单行仅去掉交互提交产生的行终止符，多行用文件/stdin。
- 来源互斥。不提供 `--value 明文`、位置参数明文或管理写入自动读取本机环境的快捷方式。

不要把值写进命令参数、echo、源码或 Shell 历史。自行保护输入文件和 CI 日志。用校验证书的 HTTPS 或 SSH 转发；普通 HTTP 无法保护写入与连接 token。

## 元数据与并发修改

list 返回按名称排序的全量元数据，get 返回 id/name/description/version/created_at/updated_at/etag。全局 `--output json` 可用于元数据；verbose 不打印写请求正文。每次成功 update 都增加版本，包括仅改说明。

update/delete 先读取元数据，再用精确 ETag 发送 If-Match。412 表示并发修改或同名重建，重新加载后决定，不自动覆盖。删除需要确认；明确授权的自动化可用：

```bash
agc secrets delete demo-signing-key --yes
```

404 不表示重复删除成功；503 是存储错误，不是空列表或配额错误。名称/说明可进入 MCP Agent 上下文，必须非秘密。

## 引用不等于 env 值

```bash
agc run --env APP_ENV=demo --secret API_KEY=demo-signing-key \
  'test -n "$API_KEY" && printf "%s\n" "$APP_ENV"'
agc code --language python --secret API_KEY=demo-signing-key --file ./trusted_task.py
```

每项使用可重复的 `--secret ENV_NAME=secret-name`，两端必填，不支持 `--secret NAME`。重复目标与 env 冲突拒绝。`--env NAME` 仍读取**客户端环境值**，不是服务端查询。

inline、file/stdin 和长命令暂存路径都保留引用；dry-run 只展示引用，不解析、不验证存在性。见[执行限额与示例](/zh/guide/cli/exec#secret-引用)。

## 轮换、错误与结果未知

轮换影响后续解析，不修改已有进程或后台后代；删除阻止新解析，不撤销供应商凭据。不修改 Computer policy 或其他请求。

创建/更新/删除和执行不自动重试，也不向任意 Location 重定向。响应丢失、超时或管理写入 **5xx** 可能已提交：停止写入、先核实。元数据不能证明具体值已保存。未知创建不能仅凭同名认领删除，清理不能覆盖/删除并发修订；所有者解决不确定性后才决定是否再提交。

执行输出、异常和获准读取的文件**不自动脱敏**。注入前阅读 [Secrets 最佳实践](/zh/guide/secrets#最佳实践)。
