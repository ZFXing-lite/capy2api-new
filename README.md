# capy2api

把 **capy.ai** 变成 **OpenAI / Anthropic / OpenAI-Responses 三协议兼容 API**。
一个二进制、零外部依赖、纯 Go 标准库，自带控制台。

```
┌──────────────┐  /v1/chat/completions   ┌──────────────┐                  ┌────────────────────────┐
│ OpenAI SDK   │  /v1/responses          │              │  Clerk JWT       │ api.capy.ai  /app/*    │
│ Claude Code  │  /v1/messages           │   capy2api   │ ───────────────▶ │  (网页端私有协议)       │
│ Codex / Cline│  SSE 流式 / 工具调用     │   （网关）   │                  ├────────────────────────┤
└──────────────┘                         │              │  capy_ API key   │ api.capy.ai /api/v1    │
                                         └──────┬───────┘ ───────────────▶ │  (官方公开 API)         │
                                                │                         └────────────────────────┘
                                                ▼
                                        内嵌控制台（账号 / 密钥 / 模型 / 日志 / 设置）
```

## 它到底在翻译什么

Capy 网页端不是 chat 接口，是 **agent 线程接口**：建线程、发消息、读事件、看提交。
网关做的是把「agent 的一回合」逐项映射成「一次 chat completion」：

| 客户端概念 | Capy 侧对应物 | 网关处理 |
| --- | --- | --- |
| `messages[]` | 一条 agent 消息 | 折成 transcript，system 单独成段 |
| `tools[]` + `tool_calls` | 上游没有客户端工具通道 | 文本协议 `capy2api.tools.v1`，模型出 JSON 决策，客户端执行 |
| `stream:true` | 只有提交后才有完整正文 | 实时 WS 拿增量做首字/测速，正文以提交事件为准 |
| `usage` | 事件里的 `usage` + `contextTokens` | 归一成三种协议的 usage 字段 |
| 会话复用 | 同一条上游线程 | 会话键 → 线程映射，prompt cache 命中率高 |
| 账号限额 | Clerk 会话 + 组织目录 | 账号池：并发闸门、冷却、自动停用 |

**工具由客户端执行**，网关只做协议转换，不碰你的磁盘，也不跑命令。

## 快速开始

```bash
make build                       # 产物 bin/capy2api
export CAPY2API_ADMIN_PASSWORD='换成你的口令'
./bin/capy2api                   # 默认 127.0.0.1:7864
```

打开 <http://127.0.0.1:7864/> → 「账号」→ 填 cookie 导入 → 「密钥」签一个 `sk-capy-…`。

### 导入账号

网页端通道需要 Clerk 的 `__client` cookie：

1. 浏览器正常登录 capy.ai
2. 打开开发者工具 → Network → 找任一发往 `clerk.capy.ai` 的请求
3. 复制请求头里 `__client` 的值（带不带 `__client=` 前缀都行）
4. 面板「账号」页粘贴，点「导入并校验」

导入时会真实调一次上游校验凭据：cookie 失效会立刻报错，不会写脏数据。

也可以用命令行：

```bash
./bin/capy2api import --cookie '__client=...' --name acct-main
./bin/capy2api models          # 列出该账号能用的免费模型
./bin/capy2api keys --create my-client --rpm 60
```

### 客户端接入

```bash
# OpenAI SDK / dsh / Cursor
export OPENAI_BASE_URL=http://127.0.0.1:7864/v1
export OPENAI_API_KEY=sk-capy-...

# Claude Code
export ANTHROPIC_BASE_URL=http://127.0.0.1:7864
export ANTHROPIC_AUTH_TOKEN=sk-capy-...

# Codex（Responses 协议）
# base_url = http://127.0.0.1:7864/v1   wire_api = responses
```

```bash
curl http://127.0.0.1:7864/v1/chat/completions \
  -H "authorization: Bearer $KEY" -H 'content-type: application/json' \
  -d '{"model":"deepseek/deepseek-v4.1-flash-ads","messages":[{"role":"user","content":"你好"}]}'
```

模型名不认识也不会报错：网关会回退到该账号目录里第一个免费模型。

## 接口清单

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/v1/models` | 免费模型目录（含上下文/输出上限、思考档位） |
| POST | `/v1/chat/completions` | OpenAI 协议：流式、工具调用、`reasoning_content`、usage |
| POST | `/v1/responses` | OpenAI Responses：完整事件序列 `response.created` → `response.completed` |
| POST | `/v1/messages` | Anthropic：`thinking` 块、`tool_use`/`tool_result`、`input_json_delta` |
| POST | `/v1/messages/count_tokens` | 本地估算（不调上游，零费用） |
| GET | `/healthz` | 存活检查 |
| GET | `/status` | 池状态、模型、引擎参数 |
| GET/POST | `/admin/accounts` | 账号列表 / 导入 |
| POST/DELETE | `/admin/accounts/{id}` | 启用、停用、冷却、刷新目录、删除 |
| GET/POST | `/admin/keys` | 密钥列表 / 签发（明文只回一次） |
| POST/DELETE | `/admin/keys/{id}` | 启停 / 删除 |
| GET | `/admin/logs` | 最近 500 条调用日志 |
| GET/POST | `/admin/settings` | 读 / 改运行时引擎参数 |
| GET | `/admin/fingerprint` | 指纹隔离体检（相似度、维度分布、共用出口告警） |
| GET/POST | `/admin/keepalive` | 保活状态 / 立即续期 |
| GET | `/admin/test` | 逐账号拉目录做连通性自检 |
| POST | `/admin/cleanup` | 清理上游残留线程 |

除 `/healthz` 与面板外，`/v1/*` 需要 `Authorization: Bearer sk-capy-...`，
`/admin/*` 需要管理口令（`CAPY2API_ADMIN_PASSWORD` 或 `capy2api admin-key` 打印的值）。

## 多账号与防关联

上游按**设备 / 会话**维度识别流量。整池账号共用一套 UA、时区、语言和出口，
上游不需要复杂算法就能把它们聚成同一来源——一次判定失败，整池连坐。
所以每个账号在网关里都有一套**独立身份**。

### 指纹隔离

导入账号时服务端从组合空间里分配一个**独占槽位**，据此派生：

| 维度 | 说明 |
| --- | --- |
| User-Agent | 平台（macOS/Windows/Linux）× UA 变体 × Chrome 版本 |
| `x-capy-client-id` | 每账号唯一且稳定，`capy-web-<16 hex>` |
| 时区 + 语言 | 成对绑定（`Asia/Tokyo` 配 `ja-JP`），避免「时区语言互相矛盾」 |
| `sec-ch-ua*` | 与 UA 平台严格一致，含 `full-version-list` |
| 屏幕 / 配色 / 核心数 / 内存 | 与平台匹配的合理取值 |
| 出口 IP | 可给每个账号绑定独立代理 |

关键性质：**槽位分配是一一映射**。实测 38976 个槽位产出 38976 种唯一组合，
5000 个账号零碰撞。这是刻意设计的——早期版本用「各维度独立哈希 +
算术估算空间」，500 个账号里就有 4 对指纹完全相同，等于主动把账号配对。

面板「指纹」页有隔离体检：给出两两最大/平均相似度、维度分布、
共用出口告警，以及 `isolated` / `at_risk` 结论。

```bash
curl http://127.0.0.1:7864/admin/fingerprint -H "authorization: Bearer $ADMIN"
```

### 出口绑定

```bash
# 导入时指定该账号独占出口
./bin/capy2api import --cookie '__client=...' --proxy 'socks5://127.0.0.1:1080'
```

面板「账号」页也有对应输入框。不给就用全局 `CAPY2API_PROXY`；
体检会把「多个账号共用同一出口」列为告警。

### 账号选择：纯轮询

多账号是**等权轮询**（round-robin），不是优先级也不是加权：

- `p.rr` 递增，依次尝试下一个账号
- 冷却中 / 已停用 / 并发已满（默认 2）→ 跳过，试下一个
- 全部不可用 → `429 all_cooling`
- 指定了模型时，先在该账号目录里确认这个模型确实可用（`PickFor`）

为什么并发默认 2：实测同账号并发 ≥3 上游会排队，首字固定卡 ~90 秒。
闸门挂在 2，宁可慢也别把池打挂。

### 账号登录方式：同步校验后落盘

不是回调。导入时**立即**用该账号派生的指纹真实调一次 `GET /app/organizations`：

- 通过 → 解析组织、分配槽位、AES-256-GCM 加密 cookie 后写入 `state.json`
- 失败 → 直接返回错误，**不写任何脏数据**

坏号留在池里比拒绝导入危险得多：它会在真正接活时才暴露，把用户侧报错变成延迟失败。

## 账号保活

Clerk 的 `__client` cookie 会因空闲过期、被撤销或安全策略重置而失效。
网关主动续期，而不是等第一个请求失败才发现。

每账号一个独立调度循环（不同账号到期时间不同，合并成批处理会让最不着急的
那个决定所有人的节奏），默认 30 分钟一次：

1. **滑动续期**：强制重新换发 JWT（换票本身就是会话活跃证明）
2. **资格同步**：拉一次模型目录，确认免费模型资格仍在
3. **失效处置**：401/403 记录失败；**连续 2 次**才停用并落盘

为什么是 2 次而不是 1 次：单次 401 可能只是上游瞬时抖动，
直接停用会把可用账号误杀。非鉴权类错误（网络抖动）只记录不计入判死。

首次运行时间按账号 ID 哈希散开，避免所有账号同一秒砸向 Clerk。

```bash
# 查看保活状态
curl http://127.0.0.1:7864/admin/keepalive -H "authorization: Bearer $ADMIN"

# 立即全池续期
curl -X POST http://127.0.0.1:7864/admin/keepalive \
  -H "authorization: Bearer $ADMIN" -H 'content-type: application/json' \
  -d '{"action":"all"}'
```

关闭：`CAPY2API_KEEPALIVE=0`。调整间隔：`CAPY2API_KEEPALIVE_INTERVAL=15`（分钟）。

## 配置

| 环境变量 | 默认 | 说明 |
| --- | --- | --- |
| `CAPY2API_LISTEN` | `127.0.0.1:7864` | 监听地址 |
| `CAPY2API_DATA` | `./data` | 状态目录（`state.json` + `state.key`） |
| `CAPY2API_ADMIN_PASSWORD` | 空 | 管理口令；留空则用自动生成值，且仅回环可访问管理接口 |
| `CAPY2API_STATE_KEY` | 空 | 落盘加密密钥（32 字节 hex/base64）；留空自动生成 `data/state.key` |
| `CAPY2API_PROXY` | 空 | 上游出口代理，`http://` 或 `socks5://` |
| `CAPY2API_API_BASE` | `https://api.capy.ai` | 网页端 API 基址 |
| `CAPY2API_CLERK_BASE` | `https://clerk.capy.ai` | Clerk 基址 |
| `CAPY2API_KEYLESS` | `0` | 设 `1` 允许回环无密钥调用（只适合本机试用） |
| `CAPY2API_MODE` | `thread` | 线程落点：`thread` / `web` / `device` |
| `CAPY2API_TURN_TIMEOUT` | `360` | 回合超时（秒） |
| `CAPY2API_ALLOWED_MODELS` | 空 | 全局模型白名单，逗号分隔 |
| `CAPY2API_KEEPALIVE` | `1` | 设 `0` 关闭账号保活 |
| `CAPY2API_KEEPALIVE_INTERVAL` | `30` | 保活间隔（分钟） |

线程模式三选一：

- `thread`（默认）：从模板线程派生子线程，**不需要桌面端在线、不消耗云机器额度**
- `web`：项目 + 云机器，需要账号有额度
- `device`：跑在你登录的那台机器上，需要桌面端在线

## 工具调用是怎么工作的

```
客户端（Claude Code / dsh / Cursor）
  │  发 messages + tools
  ▼
网关：把工具定义和对话历史编码进提示词，要求模型只输出 JSON 决策
  ▼
模型：{"protocol":"capy2api.tools.v1","request_id":"…","kind":"tool_calls",
       "calls":[{"name":"Read","arguments":{"path":"a.txt"}}]}
  ▼
网关：严格校验（协议版本 / 请求标识 / 工具名 / JSON Schema）→ 翻译成标准 tool_calls
  ▼
客户端执行工具（读文件 / 写文件 / 跑命令 / MCP）
  ▼
客户端把结果发回 → 模型继续 → 最终回答
```

几条硬规则：

- **校验不过就不发**：未知工具、缺必填参数、参数类型不符、并行数超限，一律不出工具调用
- **不从普通文本猜调用**：模型直接说人话就是回答，只有 `kind=tool_calls` 才算调用
- **工具模式下不流式吐原始 JSON**：等完整决策校验通过才发帧，避免客户端收到半截参数
- **截断可抢救**：决策 JSON 被上游截断时，把已写出的 `content` 救出来当回答，而不是整轮报错

## 设计取舍

**为什么不用公开 API 取代网页端？** 两条通道都实现了：网页端 `/app/*` 支持广告赞助的免费模型，
官方 `api.capy.ai/api/v1` 是配额/订阅模型。面板导入账号时填 `api_key` 即启用官方通道。

**为什么流式不是逐 token？** 上游的 committed 事件给的是整段正文。实时 WS 有增量，但那是
「预览」——浏览器读得慢或回合太大时上游会丢帧。所以增量只用于首字延迟和测速，
**最终正文以提交事件为准**，宁可慢一点也不能让客户端拿到半截内容。

**为什么单进程？** 状态文件不做跨进程锁。多实例共享 `data/` 会互相覆盖，
所以明确不支持：要扩容就多开端口、各自一份状态目录。

**为什么账号并发默认 2？** 实测同账号并发 ≥3 上游会排队，首字固定卡 ~90 秒。
闸门设在 2，宁可慢也别把池打挂。

## 安全

- 账号 cookie 与官方 API key 用 **AES-256-GCM** 加密后才落盘；`state.json` / `state.key` 权限 `0600`
- 客户端密钥只存 **SHA-256 哈希 + 前缀**，明文只在签发时返回一次
- 面板对静态资源下发严格 CSP，不引外部 CDN
- 未设管理口令时管理接口只允许回环访问
- `CAPY2API_KEYLESS=1` 会让回环调用免密钥——只在本机试用时开

`config`、`data/`、日志都可能含敏感信息，不要提交到仓库。

## 已知限制

- 图片/文档/音频输入不支持：上游文本通道处理不了，网关明确报错而不是静默丢弃
- `max_tokens` 是客户端元数据：不强制截断，由上游决定何时停
- 严格结构化输出（`response_format.json_schema`）未实现
- `tool_choice` 的三态语义靠提示词约束 + 网关校验，不是上游原生能力
- 上下文超限时按尾部保留策略裁剪旧历史，会丢最早的对话
- 上游协议是私有的，随时可能变；变了要跟着改 `internal/capy`
- 指纹只覆盖 HTTP 层特征，**不含 TLS 指纹**（两者不同源，做一个假 TLS 反而更显眼）
- 槽位分配不支持在线"换设备"：换指纹需要重建账号（重建会重新分配槽位）

## 开发

```bash
make test        # go test ./... -race
make vet         # go vet ./...
make build       # bin/capy2api
make cross       # 交叉编译多平台
```

目录：

```
cmd/capy2api/         入口：serve / import / models / keys / admin-key
internal/capy/        上游：Clerk 认证、/app API、实时 WS、回合引擎、工具协议、官方 SSE
internal/pool/        账号池：并发闸门、冷却、轮询、目录缓存
internal/store/       持久化：加密落盘、密钥哈希、配额、日志
internal/gateway/     协议层：三协议解析/响应/SSE、提示渲染、决策解析、执行引擎
internal/server/      HTTP：路由、鉴权、管理接口
internal/fingerprint/ 指纹派生（独占槽位、组合空间、相似度体检）
internal/keepalive/   账号保活（滑动续期、资格同步、失效处置）
internal/panel/       内嵌控制台（单文件 HTML）
```

## License

MIT
