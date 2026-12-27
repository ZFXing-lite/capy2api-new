"""出口管理：注册机必须换 IP，直连跑不了几个账号。

实测结论（2026-12，本机 23.94.147.238）：
- 连续探测 5~8 次后，accounts.capy.ai 开始返回 `403 + "Just a moment..."`
  （Cloudflare 挑战页），而 capy.ai 主站仍 200——说明是 Clerk 托管域
  独立的 IP 级策略，不是全局封禁。
- 既然 `accounts.capy.ai`（注册页）和 `clerk.capy.ai`（API）走同一套
  Clerk 托管，注册流量必须从**未被挑战的出口**发出。

所以注册机把出口当作一等公民：
- 每账号一个出口，轮换使用
- 出口健康台账：失败一次记一次，超过阈值冷却
- 出口预检：注册前先探一次注册页，403 直接跳过这个出口
"""

from __future__ import annotations

import random
import time
from dataclasses import dataclass, field
from typing import Optional

import requests

# 判断是否被 CF 挑战：403 + 特征文案
CHALLENGE_MARKERS = ("just a moment", "checking your browser", "cf-challenge", "attention required")
PROBE_URL = "https://accounts.capy.ai/sign-up"
PROBE_UA = (
    "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) "
    "AppleWebKit/537.36 (KHTML, like Gecko) Chrome/154.0.0.0 Safari/537.36"
)


@dataclass
class Endpoint:
    """一个出口。"""

    url: str = ""  # 空表示直连
    fails: int = 0
    last_error: str = ""
    cooldown_until: float = 0.0
    uses: int = 0

    @property
    def label(self) -> str:
        return self.url or "(直连)"

    def available(self) -> bool:
        return time.time() >= self.cooldown_until

    def record_ok(self) -> None:
        self.fails = 0
        self.last_error = ""
        self.uses += 1

    def record_fail(self, err: str, cooldown: float = 600.0) -> None:
        self.fails += 1
        self.last_error = err
        # 失败越多冷却越久，封顶 1 小时
        backoff = min(cooldown * (2 ** (self.fails - 1)), 3600.0)
        self.cooldown_until = time.time() + backoff


class EgressPool:
    """出口池：轮换 + 预检 + 健康台账。"""

    def __init__(self, proxies: list[str], probe_timeout: float = 20.0):
        self.endpoints = [Endpoint(url=p) for p in proxies] or [Endpoint(url="")]
        self.probe_timeout = probe_timeout
        self._idx = 0

    def next(self) -> Optional[Endpoint]:
        """取下一个健康出口。

        轮询而不是随机：随机会让某些出口被打得更频繁，
        更容易触发该出口自己的限速。
        """
        n = len(self.endpoints)
        for offset in range(n):
            ep = self.endpoints[(self._idx + offset) % n]
            if ep.available():
                self._idx = (self._idx + offset + 1) % n
                return ep
        return None

    def probe(self, ep: Endpoint) -> tuple[bool, str]:
        """探测出口是否还能访问注册页。

        返回 (可用, 原因)。被 CF 挑战的出口直接判死，不会「试一下再说」——
        注册流程中途被挑战比一开始就被拒更浪费。
        """
        proxies = None
        if ep.url:
            proxies = {"http": ep.url, "https": ep.url}
        try:
            resp = requests.get(
                PROBE_URL,
                headers={"user-agent": PROBE_UA, "accept": "text/html"},
                proxies=proxies,
                timeout=self.probe_timeout,
                allow_redirects=True,
            )
        except Exception as exc:  # noqa: BLE001
            return False, f"连接失败: {exc}"

        body = (resp.text or "").lower()
        if resp.status_code == 403 or any(m in body for m in CHALLENGE_MARKERS):
            return False, "被 Cloudflare 挑战（403）"
        if resp.status_code >= 500:
            return False, f"上游 {resp.status_code}"
        if resp.status_code != 200:
            return False, f"HTTP {resp.status_code}"

        return True, "ok"

    def ensure_healthy(self) -> Optional[Endpoint]:
        """取一个确定可用的出口；全部不可用返回 None。"""
        for _ in range(len(self.endpoints)):
            ep = self.next()
            if ep is None:
                return None
            ok, reason = self.probe(ep)
            if ok:
                ep.record_ok()
                return ep
            ep.record_fail(reason)
        return None

    def report(self) -> list[dict]:
        return [
            {
                "endpoint": ep.label,
                "available": ep.available(),
                "fails": ep.fails,
                "uses": ep.uses,
                "last_error": ep.last_error,
                "cooldown_sec": max(0, int(ep.cooldown_until - time.time())),
            }
            for ep in self.endpoints
        ]


def load_proxies(path: str) -> list[str]:
    """从文件读代理列表，忽略空行与注释。"""
    out: list[str] = []
    try:
        with open(path, encoding="utf-8") as fh:
            for line in fh:
                line = line.strip()
                if not line or line.startswith("#"):
                    continue
                out.append(line)
    except FileNotFoundError:
        pass
    return out


def quick_check(proxies: list[str]) -> list[dict]:
    """对一批出口做一次性预检（CLI 用）。"""
    pool = EgressPool(proxies)
    results = []
    for ep in pool.endpoints:
        started = time.time()
        ok, reason = pool.probe(ep)
        results.append(
            {
                "endpoint": ep.label,
                "ok": ok,
                "reason": reason,
                "ms": int((time.time() - started) * 1000),
            }
        )
    return results
