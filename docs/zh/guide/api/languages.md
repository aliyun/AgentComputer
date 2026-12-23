# GET /api/v1/languages

读取当前生效执行模式的语言检测结果。`run_code` 仅支持 Python（`python`）、JavaScript（`javascript`）和 Go（`golang`）。Agent Computer 在实际运行代码的环境中检查 `python3 --version`、`node --version` 和 `go version`：

- `local`：执行器初始化时，在服务使用的宿主机环境中检测。
- `local-restricted`：执行器初始化时，在与 `run_code` 相同的受限环境中检测。仅宿主机可用的解释器不计入结果。
- `docker`：在 Computer 正常启动或唤醒时，在实际容器内检测。宿主机解释器和镜像的软件包清单不作为可用依据。如果首次 `run_code` 调用启动了 Computer，会在同一容器内先检测再执行。

控制台、本接口、MCP `get_supported_languages` 和 `run_code` 使用同一份检测结果。查询语言不会触发探测、拉取镜像、创建或唤醒容器。不支持手工配置运行时，也不会回退到其他环境。要运行固定列表之外的语言，可通过 Shell 调用所选环境中已经安装的解释器。

## curl 示例

```bash
curl http://<server-ip>:8080/api/v1/languages \
  -H "Authorization: <your-token>"
```

响应包含 `mode`、`languages`（检测到的语言代码列表）和 `status`：

| 状态 | 含义 |
| --- | --- |
| `pending` | 当前环境尚无检测结果。 |
| `ready` | 至少一种受支持的解释器通过检测。 |
| `unavailable` | 未找到任何受支持的解释器。 |
| `failed` | 检测失败，没有受支持的解释器通过检测。 |

若返回 `failed_commands`，其中列出探测失败的命令，其他解释器仍可能可用。`last_detected: true` 表示结果来自同一个 Computer 冻结或停止前的检测；新容器不会沿用旧结果。
