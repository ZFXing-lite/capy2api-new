# Claude Code 接入

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:7864
export ANTHROPIC_AUTH_TOKEN=sk-capy-你的密钥
claude -p "读一下 README.md 并总结要点"
```

网关会把 Claude Code 的 `Read`/`Edit`/`Bash` 等工具定义编码进提示词，
模型输出 JSON 决策后翻译成标准 `tool_use` 块交回 Claude Code 执行。

注意：

- `thinking.budget_tokens` 会映射成上游的思考档位（≥16000 → high，≥4000 → medium，否则 low）
- 历史里的 `thinking`/`redacted_thinking` 块不会回灌给上游，避免污染提示
- `tool_choice: {type:"any"}` 映射成 `required`，`{type:"tool",name}` 映射成指定函数
