# Codex 接入（Responses 协议）

`~/.codex/config.toml`：

```toml
model_provider = "capy"

[model_providers.capy]
name = "capy2api"
base_url = "http://127.0.0.1:7864/v1"
wire_api = "responses"
env_key = "OPENAI_API_KEY"
```

```bash
export OPENAI_API_KEY=sk-capy-你的密钥
codex
```

网关会按 Responses 规范完整发事件序列：
`response.created` → `response.in_progress` → `response.output_item.added` →
`response.output_text.delta`… → `response.output_text.done` → `response.completed`。

宿主工具（`web_search`、`computer_use` 等）会被过滤，因为上游无法执行它们。
