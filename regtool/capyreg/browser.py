"""浏览器驱动：走完 Clerk 注册，产出 __client cookie。

为什么必须走浏览器：
实测直接 POST /v1/client/sign_ups 返回 `captcha_missing_token`。
Capy 的 Clerk 实例开了 Turnstile（smart 模式），token 只能由
真实浏览器环境产出。所以这里用 Playwright 驱动真 Chrome。

流程：
    打开注册页
      → 填 email / password / name
      → Turnstile 自动解（smart 模式通常在交互前判定）
      → 提交，进入 email_code 验证
      → 从邮箱取验证码填入
      → 进入 after_sign_up_url
      → 从 cookie 里导出 __client

关键约束：
- 每个账号一个全新 context（独立 cookie jar / 缓存 / 指纹）
- 每个账号绑独立出口（代理），否则同 IP 批量注册秒锁
- 反自动化：隐藏 webdriver 特征、模拟真实输入节奏
"""

from __future__ import annotations

import time
from datetime import datetime
from typing import Optional

from playwright.sync_api import (
    Browser,
    BrowserContext,
    Page,
    TimeoutError as PWTimeout,
    sync_playwright,
)

from .config import Stage
from .mailbox import Mailbox, extract_code, extract_link

CLERK_BASE = "https://clerk.capy.ai"
SIGN_UP_URL = "https://accounts.capy.ai/sign-up"


class RegisterError(RuntimeError):
    """注册流程失败，携带阶段信息。"""

    def __init__(self, stage: str, message: str):
        super().__init__(message)
        self.stage = stage


# 隐藏自动化特征的注入脚本。
#
# 只做「让页面看起来像真人浏览器」的最小集合，不堆砌上百项属性——
# 过度伪造反而会产生不一致（比如 navigator.webdriver 是 false
# 但 plugins 数组是空的）。
STEALTH_JS = """
Object.defineProperty(navigator, 'webdriver', {get: () => undefined});
Object.defineProperty(navigator, 'languages', {get: () => ['en-US', 'en']});
Object.defineProperty(navigator, 'plugins', {
  get: () => [1, 2, 3, 4, 5].map(() => ({name: 'Chrome PDF Plugin'})),
});
window.chrome = window.chrome || {runtime: {}};
const origQuery = window.navigator.permissions.query;
window.navigator.permissions.query = (p) =>
  p.name === 'notifications'
    ? Promise.resolve({state: Notification.permission})
    : origQuery(p);
"""


class BrowserDriver:
    """一个可复用的浏览器实例，按账号开独立 context。"""

    def __init__(self, cfg):
        self.cfg = cfg
        self._pw = None
        self._browser: Optional[Browser] = None

    def __enter__(self) -> "BrowserDriver":
        self._pw = sync_playwright().start()
        launch_args = [
            "--disable-blink-features=AutomationControlled",
            "--disable-dev-shm-usage",
            "--no-first-run",
            "--no-default-browser-check",
            "--disable-features=IsolateOrigins,site-per-process",
        ]
        kwargs = {
            "headless": self.cfg.headless,
            "args": launch_args,
            "ignore_default_args": ["--enable-automation"],
        }
        if self.cfg.chrome_path:
            kwargs["executable_path"] = self.cfg.chrome_path
        else:
            # 优先用系统 Chrome，版本越新 Turnstile 越容易过
            try:
                self._browser = self._pw.chromium.launch(channel="chrome", **kwargs)
            except Exception:
                self._browser = self._pw.chromium.launch(**kwargs)
            return self
        self._browser = self._pw.chromium.launch(**kwargs)
        return self

    def __exit__(self, *exc) -> None:
        try:
            if self._browser:
                self._browser.close()
        finally:
            if self._pw:
                self._pw.stop()

    def new_context(self, proxy: str = "") -> BrowserContext:
        if not self._browser:
            raise RegisterError(Stage.BROWSER, "浏览器未启动")

        kwargs = {
            "viewport": {"width": 1440, "height": 900},
            "locale": "en-US",
            "timezone_id": "America/Los_Angeles",
            "user_agent": (
                "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) "
                "AppleWebKit/537.36 (KHTML, like Gecko) "
                "Chrome/154.0.0.0 Safari/537.36"
            ),
        }
        if proxy:
            kwargs["proxy"] = _parse_proxy(proxy)

        ctx = self._browser.new_context(**kwargs)
        ctx.add_init_script(STEALTH_JS)
        return ctx


def _parse_proxy(proxy: str) -> dict:
    """把 socks5://user:pass@host:port 转成 Playwright 的 proxy 配置。"""
    from urllib.parse import urlparse

    p = urlparse(proxy)
    out = {"server": f"{p.scheme}://{p.hostname}:{p.port}"}
    if p.username:
        out["username"] = p.username
    if p.password:
        out["password"] = p.password
    return out


def register_one(
    driver: BrowserDriver,
    cfg,
    mailbox: Mailbox,
    email_addr: str,
    password: str,
    first_name: str,
    last_name: str,
    proxy: str = "",
) -> dict:
    """注册单个账号，返回 {cookie, client_id, session_id}。

    失败抛 RegisterError，带 stage。
    """
    started = time.time()
    ctx = driver.new_context(proxy=proxy)
    page = ctx.new_page()
    page.set_default_timeout(int(cfg.account_timeout * 1000))

    try:
        _goto_signup(page)

        _fill_signup(page, email_addr, password, first_name, last_name)

        _submit_and_wait_captcha(page)

        # 提交后有两种走向：直接进验证码页，或者报错
        _handle_post_submit(page)

        # 取验证码
        mail = mailbox.wait_for(email_addr, timeout=cfg.account_timeout, since=datetime.now())
        if not mail:
            raise RegisterError(Stage.VERIFY_EMAIL, "等待验证邮件超时")

        code = extract_code(mail)
        if code:
            _fill_code(page, code)
        else:
            link = extract_link(mail)
            if not link:
                raise RegisterError(Stage.VERIFY_EMAIL, "邮件里既没有验证码也没有链接")
            page.goto(link, wait_until="domcontentloaded")
            time.sleep(2)

        _wait_authenticated(page)

        # 导出 cookie：__client 是网关真正需要的
        cookies = ctx.cookies()
        cookie_str = _cookie_header(cookies, "__client")
        if not cookie_str:
            raise RegisterError(Stage.COOKIE, "注册成功但没拿到 __client cookie")

        client_id = _cookie_value(cookies, "__client")
        return {
            "cookie": cookie_str,
            "client_id": client_id,
            "session_id": "",
            "ms": int((time.time() - started) * 1000),
        }

    except RegisterError:
        raise
    except PWTimeout as exc:
        raise RegisterError(Stage.SUBMIT, f"页面操作超时: {exc}") from exc
    except Exception as exc:
        raise RegisterError(Stage.BROWSER, f"浏览器异常: {exc}") from exc
    finally:
        try:
            ctx.close()
        except Exception:
            pass


def _goto_signup(page: Page) -> None:
    try:
        # 必须等 networkidle：domcontentloaded 早于 React 渲染，
        # 那时候表单还不存在（实测会误判为「表单未出现」）。
        page.goto(SIGN_UP_URL, wait_until="networkidle", timeout=60000)
    except PWTimeout as exc:
        raise RegisterError(Stage.BROWSER, f"打开注册页超时: {exc}") from exc

    try:
        page.locator('input[name="emailAddress"]').first.wait_for(state="visible", timeout=30000)
    except PWTimeout as exc:
        raise RegisterError(Stage.BROWSER, "注册表单未出现（可能被地区限制或需要 JS）") from exc
    time.sleep(_jitter(0.6, 1.4))


def _fill_signup(page: Page, email_addr: str, password: str, first: str, last: str) -> None:
    """按真人节奏填表：逐字段、带停顿、不完全清空重填。"""
    _type_into(page, 'input[name="emailAddress"]', email_addr)
    time.sleep(_jitter(0.4, 0.9))

    # 姓名是可选的，但填了更像真人
    for sel in ('input[name="firstName"]', 'input[name="lastName"]'):
        try:
            if page.locator(sel).count() > 0:
                _type_into(page, sel, first if "first" in sel else last)
                time.sleep(_jitter(0.2, 0.5))
        except Exception:
            pass

    _type_into(page, 'input[name="password"], input[type="password"]', password)
    time.sleep(_jitter(0.3, 0.7))

    # 部分版本要求二次确认密码
    try:
        if page.locator('input[name="confirmPassword"]').count() > 0:
            _type_into(page, 'input[name="confirmPassword"]', password)
            time.sleep(_jitter(0.2, 0.4))
    except Exception:
        pass


def _type_into(page: Page, selector: str, value: str) -> None:
    """逐字符输入。

    必须用 Locator.press_sequentially 而不是 ElementHandle：
    ElementHandle 没有这个方法；也不能用 fill——
    fill 是瞬时赋值，不产生 keydown/keyup 事件，行为指纹和真人差很远。
    """
    loc = page.locator(selector).first
    try:
        loc.wait_for(state="visible", timeout=15000)
    except PWTimeout as exc:
        raise RegisterError(Stage.SUBMIT, f"找不到输入框 {selector}") from exc

    loc.click()
    time.sleep(_jitter(0.1, 0.3))
    loc.fill("")  # 先清空，避免框架预填残留
    loc.press_sequentially(value, delay=_jitter(30, 90))


def _submit_and_wait_captcha(page: Page) -> None:
    """点提交，并等 Turnstile 完成。

    smart 模式下 Turnstile 通常不弹交互，但要等它算出 token。
    判断依据：页面上出现 cf-turnstile-response 隐藏域有值，
    或者提交按钮从 disabled 变可用。
    """
    btn = _find_submit_button(page)
    if not btn:
        raise RegisterError(Stage.SUBMIT, "找不到提交按钮")

    time.sleep(_jitter(0.5, 1.2))

    # 等按钮可用（Turnstile 完成前通常 disabled）
    for _ in range(60):
        try:
            if btn.is_enabled():
                break
        except Exception:
            pass
        time.sleep(0.5)

    try:
        btn.click()
    except Exception as exc:
        raise RegisterError(Stage.SUBMIT, f"点击提交失败: {exc}") from exc


def _find_submit_button(page: Page):
    """返回「可见」的提交按钮 Locator。

    实测 DOM 陷阱：Clerk 页面里第一个 button[type=submit] 是
    `<button type="submit" aria-hidden="true"></button>`——一个不可见的
    无障碍占位元素。真正的按钮是文案为 Continue 的那个。
    直接点 type=submit 会一直超时，整个流程卡死。

    所以选择顺序是「文案优先，type 兜底」，且必须 is_visible()。
    """
    candidates = [
        'button:has-text("Continue"):not([aria-hidden="true"])',
        'button:has-text("Sign up"):not([aria-hidden="true"])',
        'button:has-text("Create account"):not([aria-hidden="true"])',
        'button:has-text("Verify"):not([aria-hidden="true"])',
        'button[type="submit"]:not([aria-hidden="true"])',
    ]
    for sel in candidates:
        try:
            loc = page.locator(sel).first
            if loc.count() > 0 and loc.is_visible():
                return loc
        except Exception:
            continue
    return None


def _handle_post_submit(page: Page) -> None:
    """提交后的分支处理：验证码页 / 错误提示。"""
    deadline = time.time() + 30
    while time.time() < deadline:
        # 成功进入验证码页
        if _has_code_inputs(page):
            return

        err = _read_error(page)
        if err:
            raise RegisterError(Stage.SUBMIT, f"上游拒绝: {err}")

        time.sleep(0.6)

    # 没等到验证码框，但可能已经登录了（少数情况直接进 app）
    if _is_authenticated(page):
        return

    raise RegisterError(Stage.SUBMIT, "提交后既没进验证码页也没报错，疑似被风控静默拦截")


def _has_code_inputs(page: Page) -> bool:
    selectors = [
        'input[name="code"]',
        'input[inputmode="numeric"]',
        'input[autocomplete="one-time-code"]',
        '[data-otp-input] input',
    ]
    for sel in selectors:
        try:
            if page.locator(sel).count() > 0:
                return True
        except Exception:
            continue
    return False


def _read_error(page: Page) -> str:
    selectors = [
        '[data-localization-key*="error"]',
        ".cl-formFieldErrorText",
        '[role="alert"]',
        ".cl-errorText",
    ]
    for sel in selectors:
        try:
            loc = page.locator(sel).first
            if loc.count() > 0:
                text = (loc.inner_text() or "").strip()
                if text:
                    return text
        except Exception:
            continue
    return ""


def _fill_code(page: Page, code: str) -> None:
    """填验证码。Clerk 有两种形态：单输入框或 6 个分格。"""
    # 单框
    for sel in ('input[name="code"]', 'input[inputmode="numeric"]', 'input[autocomplete="one-time-code"]'):
        try:
            loc = page.locator(sel).first
            if loc.count() == 0 or not loc.is_visible():
                continue
            loc.click()
            loc.fill("")
            loc.press_sequentially(code, delay=_jitter(60, 140))
            time.sleep(_jitter(0.4, 0.9))
            _press_continue(page)
            return
        except Exception:
            continue

    # 分格输入
    try:
        boxes = page.locator('[data-otp-input] input, input[maxlength="1"]')
        n = boxes.count()
        if n >= len(code):
            for i, ch in enumerate(code):
                box = boxes.nth(i)
                box.click()
                box.press(ch, delay=_jitter(40, 100))
            time.sleep(_jitter(0.4, 0.9))
            _press_continue(page)
            return
    except Exception:
        pass

    raise RegisterError(Stage.VERIFY_EMAIL, "找不到验证码输入框")


def _press_continue(page: Page) -> None:
    """验证码填完后可能需要再点一次继续。"""
    # 同样要排除 aria-hidden 的占位按钮，否则点不动。
    for sel in (
        'button:has-text("Continue"):not([aria-hidden="true"])',
        'button:has-text("Verify"):not([aria-hidden="true"])',
        'button:has-text("Sign up"):not([aria-hidden="true"])',
        'button[type="submit"]:not([aria-hidden="true"])',
    ):
        try:
            loc = page.locator(sel).first
            if loc.count() > 0 and loc.is_visible() and loc.is_enabled():
                loc.click()
                return
        except Exception:
            continue


def _wait_authenticated(page: Page, timeout: float = 60.0) -> None:
    """等待真正登录成功。

    判据：跳到 capy.ai 或 cookie 里出现 __session，
    而不是「验证码框消失」——那只说明进到了下一步，不代表成功。
    """
    deadline = time.time() + timeout
    while time.time() < deadline:
        if _is_authenticated(page):
            time.sleep(_jitter(1.0, 2.0))  # 让 session cookie 落地
            return

        err = _read_error(page)
        if err:
            raise RegisterError(Stage.VERIFY_EMAIL, f"验证码被拒: {err}")

        time.sleep(0.8)

    raise RegisterError(Stage.SESSION, "登录状态未建立（超时）")


def _is_authenticated(page: Page) -> bool:
    try:
        url = page.url or ""
        if "capy.ai" in url and "sign-up" not in url and "accounts.capy.ai" not in url:
            return True
        cookies = page.context.cookies()
        names = {c.get("name") for c in cookies}
        if "__session" in names or "__client_uat" in names:
            return True
    except Exception:
        pass
    return False


def _cookie_header(cookies: list[dict], name: str) -> str:
    """构造 `__client=<value>` 形式的 cookie header。"""
    for c in cookies:
        if c.get("name") == name and c.get("value"):
            return f"{name}={c['value']}"
    return ""


def _cookie_value(cookies: list[dict], name: str) -> str:
    for c in cookies:
        if c.get("name") == name:
            return str(c.get("value") or "")
    return ""


def _jitter(low: float, high: float) -> float:
    """在区间内取随机值，模拟人手的不确定性。"""
    import random

    return random.uniform(low, high)
