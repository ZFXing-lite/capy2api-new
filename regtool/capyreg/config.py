"""注册机配置与凭据生成。

为什么这个工具是 Python 而不是 Go：整条链路必须过 Turnstile，
拿不到 token 时直接调 API 会返回 `captcha_missing_token`。
只有真实浏览器能产出 token，而 Playwright 的成熟度远高于 Go 的
浏览器驱动方案。网关本身仍是纯 Go 单二进制，注册机是独立工具。

上游限制（实测 /v1/environment）：
- block_disposable_email_domains: true  一次性邮箱域名被拒
- block_email_subaddresses: true        a+1@x.com 子地址被拒
- blocklist: enabled                    已知滥用域名被拉黑
- disable_hibp: false                   泄露库中的密码被拒
- user_lockout: 50 次 / 60 分钟         同 IP 高频注册会锁out
- captcha: turnstile, smart 模式        必须真实浏览器

这些决定了三个硬约束：
1. 必须有可控收信（自有域名 catch-all 或 API 型邮箱）
2. 必须有真实浏览器
3. 必须有节奏控制 + 出口隔离
"""

from __future__ import annotations

import secrets
import string
from dataclasses import dataclass, field
from datetime import datetime
from typing import Optional

# 常见姓名池：注册要填 first/last name，固定值会被按「同名批量注册」识别。
FIRST_NAMES = [
    "James", "Olivia", "Liam", "Emma", "Noah", "Ava", "Ethan", "Sophia",
    "Mason", "Isabella", "Lucas", "Mia", "Logan", "Charlotte", "Alex", "Amelia",
    "Daniel", "Harper", "Henry", "Evelyn", "Ryan", "Abigail", "Nathan", "Emily",
    "Kevin", "Grace", "Brian", "Chloe", "Eric", "Zoe", "Adam", "Nora",
]

LAST_NAMES = [
    "Smith", "Johnson", "Williams", "Brown", "Jones", "Garcia", "Miller", "Davis",
    "Rodriguez", "Martinez", "Hernandez", "Lopez", "Wilson", "Anderson", "Thomas", "Taylor",
    "Moore", "Jackson", "Martin", "Lee", "Thompson", "White", "Harris", "Clark",
    "Lewis", "Walker", "Hall", "Allen", "Young", "King", "Wright", "Scott",
]


@dataclass
class Config:
    """注册机配置。"""

    # ---- 收信 ----
    mail_mode: str = "imap"  # imap | api
    imap_host: str = ""
    imap_port: int = 993
    imap_user: str = ""
    imap_pass: str = ""
    mail_api_base: str = ""
    mail_api_key: str = ""
    mail_domain: str = ""

    # ---- 浏览器 ----
    headless: bool = True
    chrome_path: Optional[str] = None
    account_timeout: int = 180

    # ---- 节奏 ----
    min_interval: float = 90.0
    max_interval: float = 180.0
    concurrency: int = 1

    # ---- 出口 ----
    proxies: list[str] = field(default_factory=list)

    # ---- 入池 ----
    auto_import: bool = False
    gateway_url: str = "http://127.0.0.1:7864"
    gateway_admin: str = ""

    # ---- 输出 ----
    output_dir: str = "./accounts"

    def validate(self) -> list[str]:
        """返回配置问题列表，空表示可用。"""
        problems: list[str] = []

        if self.mail_mode == "imap":
            if not self.imap_host:
                problems.append("imap 模式需要 imap_host")
            if not self.imap_user or not self.imap_pass:
                problems.append("imap 模式需要 imap_user / imap_pass")
        elif self.mail_mode == "api":
            if not self.mail_api_base:
                problems.append("api 模式需要 mail_api_base")
        else:
            problems.append(f"未知 mail_mode: {self.mail_mode}")

        if not self.mail_domain:
            problems.append("需要 mail_domain（收信域，必须是自有 catch-all）")

        # 一次性邮箱与子地址会被上游直接拒绝，提前拦下来。
        lowered = self.mail_domain.lower()
        for bad in ("mailinator.com", "tempmail", "guerrillamail", "10minutemail", "yopmail"):
            if bad in lowered:
                problems.append(f"mail_domain 含一次性邮箱特征 {bad!r}，上游会拒绝")

        if self.auto_import and not self.gateway_admin:
            problems.append("auto_import 需要 gateway_admin")

        if self.min_interval < 30:
            problems.append("min_interval < 30 秒风险过高（上游锁out 50 次/小时）")

        return problems


@dataclass
class RegisteredAccount:
    """一次成功注册的产物。"""

    email: str
    password: str
    client_id: str = ""
    cookie: str = ""
    session_id: str = ""
    first_name: str = ""
    last_name: str = ""
    created_at: str = ""
    proxy: str = ""
    fingerprint_slot: int = 0

    def __post_init__(self) -> None:
        if not self.created_at:
            self.created_at = datetime.now().isoformat(timespec="seconds")

    def to_dict(self) -> dict:
        return {
            "email": self.email,
            "password": self.password,
            "client_id": self.client_id,
            "cookie": self.cookie,
            "session_id": self.session_id,
            "first_name": self.first_name,
            "last_name": self.last_name,
            "created_at": self.created_at,
            "proxy": self.proxy,
            "fingerprint_slot": self.fingerprint_slot,
        }


@dataclass
class Result:
    """单个账号的注册结果。"""

    ok: bool
    email: str
    account: Optional[RegisteredAccount] = None
    error: str = ""
    stage: str = ""
    ms: int = 0

    def to_dict(self) -> dict:
        d = {
            "ok": self.ok,
            "email": self.email,
            "error": self.error,
            "stage": self.stage,
            "ms": self.ms,
        }
        if self.account:
            d["account"] = self.account.to_dict()
        return d


class Stage:
    """失败阶段标记，便于定位卡点。"""

    EMAIL = "email"
    BROWSER = "browser"
    CAPTCHA = "captcha"
    SUBMIT = "submit"
    VERIFY_EMAIL = "verify_email"
    PASSWORD = "password"
    SESSION = "session"
    COOKIE = "cookie"
    IMPORT = "import"
    # 出口容量问题：所有代理都不可用
    CAPACITY = "capacity"


def gen_email(domain: str) -> str:
    """生成随机邮箱。

    不能带 '+' 子地址（上游 block_email_subaddresses 会拒），
    不能用一次性域名（block_disposable_email_domains 会拒）。
    """
    first = secrets.choice(FIRST_NAMES).lower()
    last = secrets.choice(LAST_NAMES).lower()
    suffix = secrets.token_hex(3)
    domain = domain.strip() or "example.com"
    return f"{first}.{last}{suffix}@{domain}"


def gen_password(length: int = 16) -> str:
    """生成满足 HIBP 检查的强密码。

    disable_hibp=false 意味着泄露库中的密码会被拒，
    所以用高熵随机串并保证四类字符齐全。
    """
    if length < 12:
        length = 12
    lower = "abcdefghijkmnopqrstuvwxyz"
    upper = "ABCDEFGHJKLMNPQRSTUVWXYZ"
    digit = "23456789"
    sym = "!@#$%^&*-_=+"
    allchars = lower + upper + digit + sym

    buf = [
        secrets.choice(lower),
        secrets.choice(upper),
        secrets.choice(digit),
        secrets.choice(sym),
    ]
    buf += [secrets.choice(allchars) for _ in range(length - 4)]
    # 打乱，避免固定的「小写大写数字符号」前缀模式
    secrets.SystemRandom().shuffle(buf)
    return "".join(buf)


def gen_name() -> tuple[str, str]:
    return secrets.choice(FIRST_NAMES), secrets.choice(LAST_NAMES)


def is_domain_blocked(domain: str) -> bool:
    """粗筛一次性邮箱域名（本地预检，减少无谓的上游请求）。"""
    lowered = domain.lower()
    patterns = (
        "mailinator", "tempmail", "temp-mail", "guerrillamail", "10minutemail",
        "yopmail", "throwaway", "trashmail", "sharklasers", "getnada",
        "dispostable", "maildrop", "spam4", "fakeinbox", "mailnesia",
    )
    return any(p in lowered for p in patterns)
