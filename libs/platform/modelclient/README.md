# 公共模型提供商适配器

仅供服务端使用可信运营配置。调用方提供标准 OpenAI 对话或嵌入输入，接收相同格式输出；本包不读取用户配置、保存会话或执行模型工具。`Config` 包含 `Provider`、`BaseURL`、`Model`、`APIKey`、`Revision`，其中 `Revision` 由上层索引身份使用，不作为模型API参数发送。

| Provider | 默认地址 | 支持用途 |
| --- | --- | --- |
| `deepseek` | `https://api.deepseek.com` | 对话 |
| `opencode-go` | `https://opencode.ai/inference/go/openai/v1` | 对话 |
| `openai-compatible`（空值默认） | 必须明确配置 | 对话或嵌入 |
| `anthropic-compatible` | 必须明确配置，例如API的`/v1`前缀 | 对话 |

`Validate(config, "chat")` / `Validate(config, "embedding")` 在启动时检查配置，不发网络请求。`JSON(ctx, httpClient, config, path, input, output)` 仅接受 `/chat/completions` 与 `/embeddings`；`Model` 始终使用运营配置，输入参数不会替换它。DeepSeek、OpenCode Go、Anthropic明确拒绝嵌入用途，不试探或降级。

OpenAI兼容对话保留请求字段，强制非流式；OpenCode每次生成独立随机 `x-opencode-session`，不采用真实账号或业务会话，另加 `x-opencode-client: ontology`。旧配置仅当地址精确为上述OpenCode主机/路径时启用相同适配，其他主机和路径不添加专用头。

Anthropic将标准消息中的system提取为顶层system，其余仅保留user/assistant文本多轮，发送 `/messages`、`x-api-key` 和固定 `anthropic-version: 2023-06-01`。保留max_tokens、temperature，移除OpenAI response_format。拒绝工具、非文本消息和其他不支持的生成参数。响应必须为assistant message、所有content块均为text、stop_reason为end_turn，才转换为单个 `choices[0]`、`finish_reason: stop`；工具请求、截断和额外JSON均拒绝。

地址只接受HTTPS或回环HTTP。禁重定向、CookieJar为空、无用户Cookie/CSRF，所有请求带 `AgentForge-Ontology/0.1`。请求1MiB、响应8MiB、最长25秒，上层更短ctx或客户端超时优先。失败只返回安全的 `*Error{Status,Code,Message}`，不返回原URL、密钥、上游正文或底层异常。

在 `libs/platform` 运行 `go test -count=1 ./...` 与 `go vet ./...`。真实OpenCode请求必须显式设置 `MODELCLIENT_TEST_OPENCODE_KEY` 和 `MODELCLIENT_TEST_OPENCODE_MODEL`，未配置时跳过；测试不自行读取用户凭据文件。真实服务验收与本地HTTP协议测试分别记录。
