"""注册机单元测试。

覆盖不依赖外网的部分：凭据生成、邮件解析、出口池状态机。
浏览器流程无法离线测（要过 Turnstile），靠 doctor 与真机冒烟覆盖。
"""

from __future__ import annotations

import sys
import time
from datetime import datetime, timedelta
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from capyreg.config import (  # noqa: E402
    Config,
    FIRST_NAMES,
    LAST_NAMES,
    gen_email,
    gen_name,
    gen_password,
    is_domain_blocked,
)
from capyreg.egress import EgressPool, Endpoint  # noqa: E402
from capyreg.mailbox import (  # noqa: E402
    Mail,
    _parse_date,
    _pick,
    extract_code,
    extract_link,
)


# ---------------------------------------------------------------- 凭据


def test_gen_email_basic():
    addr = gen_email("example.com")
    assert "@example.com" in addr
    assert addr == addr.lower()
    # 不能带子地址，上游 block_email_subaddresses 会拒
    assert "+" not in addr


def test_gen_email_unique():
    seen = {gen_email("example.com") for _ in range(300)}
    # 前后缀都有随机成分，300 个里允许极少碰撞但不应大面积重复
    assert len(seen) > 290


def test_gen_email_no_disposable():
    for _ in range(50):
        assert not is_domain_blocked(gen_email("example.com"))


def test_is_domain_blocked():
    for bad in ("mailinator.com", "temp-mail.org", "guerrillamail.com", "yopmail.com"):
        assert is_domain_blocked(bad), bad
    for good in ("example.com", "mydomain.io", "corp.dev"):
        assert not is_domain_blocked(good), good


def test_gen_password_requirements():
    for _ in range(50):
        pw = gen_password()
        assert len(pw) >= 12
        # 四类字符齐全：HIBP 检查通过率高
        assert any(c.islower() for c in pw)
        assert any(c.isupper() for c in pw)
        assert any(c.isdigit() for c in pw)
        assert any(c in "!@#$%^&*-_=+" for c in pw)


def test_gen_password_unique():
    pws = {gen_password() for _ in range(200)}
    assert len(pws) == 200


def test_gen_name_in_pool():
    for _ in range(20):
        first, last = gen_name()
        assert first in FIRST_NAMES
        assert last in LAST_NAMES


# ---------------------------------------------------------------- 配置


def test_config_validate_ok():
    cfg = Config(
        mail_mode="imap",
        imap_host="imap.example.com",
        imap_user="a@example.com",
        imap_pass="x",
        mail_domain="example.com",
        min_interval=90,
    )
    assert cfg.validate() == []


def test_config_validate_missing_imap():
    cfg = Config(mail_domain="example.com")
    problems = cfg.validate()
    assert any("imap_host" in p for p in problems)


def test_config_validate_disposable_domain():
    cfg = Config(
        mail_mode="imap", imap_host="h", imap_user="u", imap_pass="p",
        mail_domain="mailinator.com", min_interval=90,
    )
    problems = cfg.validate()
    assert any("一次性" in p for p in problems)


def test_config_validate_interval_too_fast():
    cfg = Config(
        mail_mode="imap", imap_host="h", imap_user="u", imap_pass="p",
        mail_domain="example.com", min_interval=5,
    )
    problems = cfg.validate()
    assert any("min_interval" in p for p in problems)


def test_config_validate_auto_import_needs_admin():
    cfg = Config(
        mail_mode="imap", imap_host="h", imap_user="u", imap_pass="p",
        mail_domain="example.com", min_interval=90, auto_import=True,
    )
    problems = cfg.validate()
    assert any("gateway_admin" in p for p in problems)


# ---------------------------------------------------------------- 邮件解析


def _mail(subject="", body="") -> Mail:
    return Mail(subject=subject, sender="noreply@clerk.capy.ai", to="a@example.com",
                body=body, date=datetime.now())


def test_extract_code_from_subject():
    assert extract_code(_mail(subject="Your code is 428913")) == "428913"


def test_extract_code_from_body():
    assert extract_code(_mail(body="Use this code to verify: 739201")) == "739201"


def test_extract_code_rejects_year_like():
    # 202401 看起来像年份/日期，不该当成验证码
    m = _mail(body="Copyright 202401")
    got = extract_code(m)
    assert got != "202401"


def test_extract_code_rejects_repeated_digits():
    assert extract_code(_mail(body="code 111111")) is None


def test_extract_code_none():
    assert extract_code(_mail(subject="Welcome", body="No numbers here")) is None


def test_extract_link_clerk():
    m = _mail(body="Click https://capy.ai/verify?ticket=abc123 to continue")
    link = extract_link(m)
    assert link is not None and "verify" in link


def test_extract_link_generic_fallback():
    m = _mail(body="Go to https://accounts.example.com/confirm/xyz789abc now")
    link = extract_link(m)
    assert link is not None and link.startswith("https://")


def test_parse_date_formats():
    assert _parse_date("2026-01-02T03:04:05") is not None
    assert _parse_date(1735689600) is not None
    assert _parse_date(datetime(2026, 1, 1)) == datetime(2026, 1, 1)
    # 无法解析时返回当前时间而不是抛错
    assert _parse_date("garbage") is not None


def test_pick_key_variants():
    assert _pick({"mail-from": "a"}, "from", "sender") is None
    assert _pick({"from": "a"}, "from") == "a"
    assert _pick({"mail_from": "b"}, "mail_from") == "b"


# ---------------------------------------------------------------- 出口池


def test_endpoint_cooldown_grows():
    ep = Endpoint(url="http://p:1")
    ep.record_fail("x", cooldown=10)
    assert not ep.available()
    first = ep.cooldown_until - time.time()
    ep.record_fail("x", cooldown=10)
    second = ep.cooldown_until - time.time()
    # 第二次冷却应更久（指数退避）
    assert second > first


def test_endpoint_cooldown_capped():
    ep = Endpoint(url="http://p:1")
    for _ in range(20):
        ep.record_fail("x", cooldown=600)
    # 封顶一小时
    assert ep.cooldown_until - time.time() <= 3600 + 5


def test_endpoint_recover():
    ep = Endpoint(url="http://p:1")
    ep.record_fail("x", cooldown=0.01)
    time.sleep(0.02)
    assert ep.available()
    ep.record_ok()
    assert ep.fails == 0


def test_pool_round_robin():
    pool = EgressPool(["http://a:1", "http://b:2", "http://c:3"])
    picked = [pool.next().label for _ in range(3)]
    assert picked == ["http://a:1", "http://b:2", "http://c:3"]


def test_pool_skips_unavailable():
    pool = EgressPool(["http://a:1", "http://b:2"])
    pool.endpoints[0].record_fail("dead", cooldown=600)
    # 连续取到的都应是 b
    for _ in range(3):
        assert pool.next().label == "http://b:2"


def test_pool_all_dead_returns_none():
    pool = EgressPool(["http://a:1"])
    pool.endpoints[0].record_fail("dead", cooldown=600)
    assert pool.next() is None


def test_pool_direct_connect_when_empty():
    pool = EgressPool([])
    assert len(pool.endpoints) == 1
    assert pool.endpoints[0].url == ""
    assert pool.endpoints[0].label == "(直连)"


def test_pool_report_shape():
    pool = EgressPool(["http://a:1"])
    rep = pool.report()
    assert len(rep) == 1
    for key in ("endpoint", "available", "fails", "uses", "last_error", "cooldown_sec"):
        assert key in rep[0]
