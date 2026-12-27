# capyreg — capy2api 注册机

批量注册 Capy 账号并直接导入 capy2api 网关号池。

> 必须用真实浏览器：Capy 的 Clerk 实例开了 **Turnstile**（smart 模式），
> 直接 POST `/v1/client/sign_ups` 会返回 `captcha_missing_token`（已实测）。
> 纯 API 方案不存在。

## 上游限制（实测 `/v1/environment`）

| 限制 | 配置值 | 影响 |
| --- | --- | --- |
| Turnstile | `captcha_enabled: true`，`captcha_provider: turnstile` | 必须真实浏览器 |
| 一次性邮箱 | `block_disposable_email_domains: true` | temp-mail 类域名被拒 |
| 子地址 | `block_email_subaddresses: true` | `a+1@x.com` 被拒 |
| 黑名单 | `blocklist: enabled` | 已知滥用域名被拒 |
| 密码泄露库 | `disable_hibp: false` | 泄露库中的密码被拒 |
| 登录锁定 | `user_lockout: 50 次 / 60 分钟` | 同 IP 高频注册会被锁 |
| 邮箱验证 | `email_address_verification: email_code` | 必须能收信取 6 位码 |

**结论：必须自备 catch-all 域名收信，且必须换 IP。**

## 出口（最重要）

实测（2026-12，出口 23.94.147.238）：连续访问注册页 5~8 次后，
`accounts.capy.ai` 开始返回 `403 + "Just a moment..."`（Cloudflare 挑战页），
而 `capy.ai` 主站仍 200 —— 是 Clerk 托管域独立的 IP 级策略。

**直连跑不了几个账号。** 注册机把出口当一等公民：

```bash
# 先预检，被挑战的出口直接剔除
python -m capyreg proxy-check --proxy-file proxies.txt

# 可用长这样：
# OK   socks5://1.2.3.4:1080        850ms  ok
# FAIL socks5://5.6.7.8:1080        120ms  被 Cloudflare 挑战（403）
# 可用 1/2
```

出口池做三件事：轮询取用、注册前预检、失败按指数退避冷却（封顶 1 小时）。
全部出口不可用时直接收尾，不空转。

## 安装

```bash
cd regtool
pip install -r requirements.txt
playwright install chromium     # 或依赖系统 Chrome
```

## 配置

需要一套能收信的域名（catch-all），两种接法：

**IMAP（推荐）**：自有域名所有邮件投到一个信箱，按收件人地址过滤。

```bash
python -m capyreg doctor \
  --mail-domain example.com \
  --imap-host imap.example.com \
  --imap-user box@example.com \
  --imap-pass '你的密码'
```

**API 型邮箱**：接 mail.tm 或自建服务，约定接口 `GET {base}/messages?address=`。

```bash
python -m capyreg doctor \
  --mail-mode api --mail-api-base https://mail.example.com/api \
  --mail-api-key xxx --mail-domain example.com
```

`doctor` 不注册，只检查：配置合法性、Playwright、收信器、上游可达性、
（可选）网关连通性。

## 注册

```bash
python -m capyreg register -n 5 \
  --mail-domain example.com \
  --imap-host imap.example.com --imap-user box@example.com --imap-pass '***' \
  --proxy-file proxies.txt \
  --gateway-url http://127.0.0.1:7864 --gateway-admin adm_xxx \
  --auto-import
```

节奏默认 90~180 秒随机间隔、串行。**这不是保守，是必须**：
上游锁out 是 50 次/小时，并发只会更快触顶，不会更快产出。

产物落在 `--output`（默认 `./accounts`）：

```
accounts/
  alice.smith4f2a.json     # 单个账号
  accounts.json            # 全量
  summary.json             # 汇总 + 失败阶段统计
```

权限 `0600`。每个账号单独存一份，中途崩溃不丢已成功的。

## 断点续跑

```bash
# 注册时没开 auto-import，事后补导
python -m capyreg import --file accounts/accounts.json \
  --gateway-admin adm_xxx
```

## 失败阶段

`summary.json` 的 `fail_stages` 直接告诉你是哪一环卡住：

| stage | 含义 | 处置 |
| --- | --- | --- |
| `email` | 收信域名预检不过 | 换域名 |
| `browser` | 页面打不开 / 被 CF 挑战 | 换出口 |
| `captcha` | Turnstile 未通过 | 换出口或 headful |
| `submit` | 提交被拒 | 看错误文案：密码太弱/域名被拉黑 |
| `verify_email` | 收不到码 / 码被拒 | 检查 catch-all 配置 |
| `session` | 验证后没建立会话 | 重试 |
| `cookie` | 拿到会话但没有 `__client` | 检查 Clerk 版本变化 |
| `capacity` | 全部出口不可用 | 补代理 |

## 与网关的配合

注册机产出的 `cookie` 就是网关 `__client` 需要的值，直接进号池。
网关会给每个账号分配**独占指纹槽位**（见主项目 README「多账号与防关联」），
所以注册时用的出口要和后续调用保持一致——`--proxy` 会随账号一起落盘并传给网关。

## 已知边界

- **浏览器流程未在本环境跑通**：当前出口被 Cloudflare 挑战（403），
  无法完成一次真实注册。表单交互、Turnstile 判定、验证码阶段的选择器
  已按真实 DOM 校准（含 `aria-hidden` 占位按钮这样的陷阱），
  但端到端只在 mock 与静态页面上验证过。
- **headless 通过率低于 headful**：smart 模式的 Turnstile 会参考
  窗口尺寸、GPU、输入时序。批量跑建议先 `--headful` 手工确认一次能过。
- **不处理手机号验证**：上游 `phone_number` 是可选项，注册用不到。
