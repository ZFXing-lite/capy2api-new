"""批量注册编排：节奏控制、出口轮换、失败分类、自动入池。

设计要点：
- 串行为主（concurrency 默认 1）：Clerk 的 user_lockout 是 50 次/60 分钟，
  并发只会更快触顶，并不更快产出。
- 每个账号间隔 90~180 秒随机：固定间隔本身就是机器特征。
- 出口按账号轮换：同一 IP 连开只会让锁out 提前。
- 失败按 stage 聚合：能一眼看出是「邮箱收不到码」还是「被 Turnstile 拦」。
"""

from __future__ import annotations

import json
import os
import random
import time
from datetime import datetime
from pathlib import Path
from typing import Callable, Optional

import requests

from .browser import BrowserDriver, RegisterError, register_one
from .config import (
    Config,
    RegisteredAccount,
    Result,
    Stage,
    gen_email,
    gen_name,
    gen_password,
    is_domain_blocked,
)
from .egress import EgressPool, load_proxies
from .mailbox import build_mailbox

Progress = Callable[[Result, int, int], None]


class Registrar:
    """批量注册器。"""

    def __init__(self, cfg: Config):
        self.cfg = cfg
        self.results: list[Result] = []
        self.accounts: list[RegisteredAccount] = []
        # 出口池接管轮换与预检：直连被 CF 挑战时不能硬跑，
        # 每注册一个都要先确认出口还活着。
        self.egress = EgressPool(list(cfg.proxies))

    def next_proxy(self) -> Optional[str]:
        """取一个健康出口；全部不可用返回 None。"""
        ep = self.egress.ensure_healthy()
        if ep is None:
            return None
        return ep.url

    def run(self, count: int, progress: Optional[Progress] = None) -> dict:
        """注册 count 个账号，返回汇总。"""
        problems = self.cfg.validate()
        if problems:
            raise ValueError("配置有问题：\n  - " + "\n  - ".join(problems))

        os.makedirs(self.cfg.output_dir, exist_ok=True)
        mailbox = build_mailbox(self.cfg)
        started = datetime.now()
        fail_stages: dict[str, int] = {}

        with BrowserDriver(self.cfg) as driver:
            for i in range(count):
                result = self._one(driver, mailbox)
                if result.stage == Stage.CAPACITY and self.cfg.proxies:
                    # 出口全挂：后面必然也失败，提前收尾而不是空转
                    self.results.append(result)
                    if progress:
                        progress(result, i + 1, count)
                    break
                self.results.append(result)
                if progress:
                    progress(result, i + 1, count)

                if result.ok and result.account:
                    self.accounts.append(result.account)
                    self._persist(result.account)
                    if self.cfg.auto_import:
                        self._import(result.account)
                else:
                    fail_stages[result.stage] = fail_stages.get(result.stage, 0) + 1

                # 最后一个不用等
                if i < count - 1:
                    self._sleep_between()

        ended = datetime.now()
        summary = {
            "total": count,
            "ok": len(self.accounts),
            "failed": count - len(self.accounts),
            "started_at": started.isoformat(timespec="seconds"),
            "ended_at": ended.isoformat(timespec="seconds"),
            "fail_stages": fail_stages,
            "output_dir": os.path.abspath(self.cfg.output_dir),
        }
        self._persist_summary(summary)
        return summary

    # ---------------------------------------------------------------- 单个

    def _one(self, driver: BrowserDriver, mailbox) -> Result:
        domain = self.cfg.mail_domain
        if is_domain_blocked(domain):
            return Result(ok=False, email="", error="收信域名疑似一次性邮箱，本地预检拒绝", stage=Stage.EMAIL)

        proxy = self.next_proxy()
        if proxy is None:
            return Result(
                ok=False, email="",
                error="没有可用出口：全部代理被 Cloudflare 挑战或连接失败",
                stage=Stage.CAPACITY,
            )

        email_addr = gen_email(domain)
        password = gen_password()
        first, last = gen_name()

        started = time.time()
        try:
            out = register_one(
                driver, self.cfg, mailbox,
                email_addr, password, first, last, proxy=proxy,
            )
            return Result(
                ok=True,
                email=email_addr,
                account=RegisteredAccount(
                    email=email_addr,
                    password=password,
                    client_id=out.get("client_id", ""),
                    cookie=out.get("cookie", ""),
                    session_id=out.get("session_id", ""),
                    first_name=first,
                    last_name=last,
                    proxy=proxy,
                ),
                ms=int((time.time() - started) * 1000),
            )
        except RegisterError as exc:
            # 被 CF 挑战的出口要标记冷却，否则下一轮还会撞同一面墙
            if exc.stage in (Stage.BROWSER, Stage.CAPTCHA) and "被" in str(exc):
                for ep in self.egress.endpoints:
                    if ep.url == proxy:
                        ep.record_fail(str(exc))
            return Result(
                ok=False, email=email_addr, error=str(exc), stage=exc.stage,
                ms=int((time.time() - started) * 1000),
            )
        except Exception as exc:  # noqa: BLE001
            return Result(
                ok=False, email=email_addr, error=str(exc), stage=Stage.BROWSER,
                ms=int((time.time() - started) * 1000),
            )

    def _sleep_between(self) -> None:
        """随机间隔，避免固定节奏。"""
        lo = self.cfg.min_interval
        hi = max(self.cfg.max_interval, lo + 1)
        time.sleep(random.uniform(lo, hi))

    # ---------------------------------------------------------------- 落盘

    def _persist(self, acc: RegisteredAccount) -> None:
        """按账号单独存一份，避免批量中途崩溃丢全部成果。"""
        path = Path(self.cfg.output_dir) / f"{acc.email.split('@')[0]}.json"
        try:
            path.write_text(json.dumps(acc.to_dict(), indent=2, ensure_ascii=False), encoding="utf-8")
            os.chmod(path, 0o600)
        except Exception:
            pass

        # 追加到总表
        all_path = Path(self.cfg.output_dir) / "accounts.json"
        try:
            existing = []
            if all_path.exists():
                existing = json.loads(all_path.read_text(encoding="utf-8"))
                if not isinstance(existing, list):
                    existing = []
            existing.append(acc.to_dict())
            all_path.write_text(json.dumps(existing, indent=2, ensure_ascii=False), encoding="utf-8")
            os.chmod(all_path, 0o600)
        except Exception:
            pass

    def _persist_summary(self, summary: dict) -> None:
        path = Path(self.cfg.output_dir) / "summary.json"
        try:
            path.write_text(json.dumps(summary, indent=2, ensure_ascii=False), encoding="utf-8")
        except Exception:
            pass

    # ---------------------------------------------------------------- 入池

    def _import(self, acc: RegisteredAccount) -> None:
        """把注册成果直接导入网关号池。"""
        url = self.cfg.gateway_url.rstrip("/") + "/admin/accounts"
        headers = {
            "authorization": f"Bearer {self.cfg.gateway_admin}",
            "content-type": "application/json",
        }
        body = {
            "name": acc.email.split("@")[0],
            "cookie": acc.cookie,
            "proxy": acc.proxy,
            "note": f"auto-registered {acc.created_at}",
        }
        try:
            resp = requests.post(url, headers=headers, json=body, timeout=60)
            if resp.status_code != 200:
                return
            data = resp.json()
            for a in data.get("accounts", []):
                if a.get("name") == body["name"]:
                    acc.fingerprint_slot = int(a.get("slot") or 0)
                    break
        except Exception:
            pass


def load_mailbox(cfg: Config):
    """对外暴露的收信器构造（供 CLI 自检）。"""
    return build_mailbox(cfg)


def doctor(cfg: Config) -> dict:
    """环境自检：不注册，只验证依赖是否就绪。"""
    report: dict = {"ok": True, "checks": []}

    def add(name: str, ok: bool, detail: str = "") -> None:
        report["checks"].append({"name": name, "ok": ok, "detail": detail})
        if not ok:
            report["ok"] = False

    # 1. 配置
    problems = cfg.validate()
    add("配置", not problems, "; ".join(problems) if problems else "ok")

    # 2. Playwright
    try:
        from playwright.sync_api import sync_playwright

        with sync_playwright() as p:
            path = p.chromium.executable_path
        add("Playwright", True, path)
    except Exception as exc:  # noqa: BLE001
        add("Playwright", False, str(exc))

    # 3. 收信
    try:
        mb = build_mailbox(cfg)
        add("收信器", True, type(mb).__name__)
    except Exception as exc:  # noqa: BLE001
        add("收信器", False, str(exc))

    # 4. 上游可达性
    try:
        r = requests.get(
            "https://clerk.capy.ai/v1/environment",
            params={"_clerk_js_version": "6.43.0"},
            headers={"origin": "https://capy.ai"},
            timeout=20,
        )
        env = r.json()
        cap = env.get("user_settings", {}).get("sign_up", {})
        add(
            "上游可达",
            r.status_code == 200,
            f"captcha={cap.get('captcha_enabled')} provider=turnstile",
        )
    except Exception as exc:  # noqa: BLE001
        add("上游可达", False, str(exc))

    # 5. 网关（可选）
    if cfg.auto_import:
        try:
            r = requests.get(
                cfg.gateway_url.rstrip("/") + "/admin/settings",
                headers={"authorization": f"Bearer {cfg.gateway_admin}"},
                timeout=15,
            )
            add("网关", r.status_code == 200, f"HTTP {r.status_code}")
        except Exception as exc:  # noqa: BLE001
            add("网关", False, str(exc))

    return report
