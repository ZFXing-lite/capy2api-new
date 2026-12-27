"""收信层：拿到 Clerk 发来的验证码 / 验证链接。

两种模式：
- imap：自有域名的 catch-all 信箱。注册时用随机地址，邮件都落到同一信箱，
  按收件人地址过滤出属于当前账号的那封。
- api：邮箱服务商提供的 HTTP API（如 mail.tm、自建服务），同样按地址过滤。

上游的一个关键点：Clerk 默认发的是 6 位数字验证码（email_code），
但也可能发带链接的邮件。两者都要能处理。
"""

from __future__ import annotations

import email
import imaplib
import re
import time
from dataclasses import dataclass
from datetime import datetime, timedelta
from email.header import decode_header
from typing import Optional

import requests

# 6 位数字验证码
CODE_RE = re.compile(r"\b(\d{6})\b")
# Clerk 的验证链接
LINK_RE = re.compile(r"https://[^\s\"'<>]*clerk[^\s\"'<>]*(?:verify|ticket|sign[-_]?up)[^\s\"'<>]*", re.I)
# 兜底：任何验证链接
ANY_LINK_RE = re.compile(r"https://[^\s\"'<>]{20,}")


@dataclass
class Mail:
    subject: str
    sender: str
    to: str
    body: str
    date: datetime
    uid: str = ""


class MailboxError(RuntimeError):
    pass


class Mailbox:
    """收信抽象基类。"""

    def wait_for(self, address: str, timeout: float = 120.0, since: Optional[datetime] = None) -> Optional[Mail]:
        raise NotImplementedError


class IMAPMailbox(Mailbox):
    """IMAP catch-all 信箱。

    要求：目标域名是 catch-all，任意前缀的邮件都投递到这个信箱。
    实现上用 IMAP SEARCH 按收件人地址过滤，并用 UID 避免重复处理。
    """

    def __init__(self, host: str, port: int, user: str, password: str, use_ssl: bool = True):
        self.host = host
        self.port = port
        self.user = user
        self.password = password
        self.use_ssl = use_ssl
        self._seen: set[str] = set()

    def _connect(self) -> imaplib.IMAP4:
        try:
            conn = (
                imaplib.IMAP4_SSL(self.host, self.port, timeout=30)
                if self.use_ssl
                else imaplib.IMAP4(self.host, self.port, timeout=30)
            )
        except Exception as exc:
            raise MailboxError(f"IMAP 连接失败: {exc}") from exc

        try:
            conn.login(self.user, self.password)
        except Exception as exc:
            raise MailboxError(f"IMAP 登录失败: {exc}") from exc

        # 部分服务商不支持 SELECT 直接进收件箱
        try:
            conn.select("INBOX", readonly=True)
        except Exception as exc:
            raise MailboxError(f"IMAP 选择 INBOX 失败: {exc}") from exc
        return conn

    def wait_for(self, address: str, timeout: float = 120.0, since: Optional[datetime] = None) -> Optional[Mail]:
        address = address.lower()
        if since is None:
            since = datetime.now() - timedelta(minutes=5)

        deadline = time.time() + timeout
        while time.time() < deadline:
            try:
                mail = self._poll(address, since)
                if mail:
                    return mail
            except MailboxError:
                # 连接抖动：等下一轮重连，不直接失败
                pass
            time.sleep(4)

        return None

    def _poll(self, address: str, since: datetime) -> Optional[Mail]:
        conn = self._connect()
        try:
            # SINCE 只精确到日期，先粗筛再按毫秒比对
            date_str = since.strftime("%d-%b-%Y")
            status, data = conn.uid("SEARCH", None, "SINCE", date_str)
            if status != "OK" or not data or not data[0]:
                return None

            uids = data[0].split()
            # 从新到旧扫
            for uid in reversed(uids[-60:]):
                uid_s = uid.decode() if isinstance(uid, bytes) else str(uid)
                if uid_s in self._seen:
                    continue

                status, parts = conn.uid("FETCH", uid_s, "(BODY.PEEK[])")
                if status != "OK" or not parts:
                    continue

                raw = b""
                for part in parts:
                    if isinstance(part, tuple) and len(part) >= 2:
                        raw += part[1]
                if not raw:
                    continue

                mail = _parse(raw, uid_s)
                if not mail:
                    continue

                # 只认发给这个地址的，别把别人的验证码用错
                if address not in mail.to.lower():
                    self._seen.add(uid_s)
                    continue

                if mail.date and mail.date.replace(tzinfo=None) < since:
                    self._seen.add(uid_s)
                    continue

                self._seen.add(uid_s)
                return mail

            return None
        finally:
            try:
                conn.logout()
            except Exception:
                pass


class APIMailbox(Mailbox):
    """API 型邮箱服务。

    约定的接口（便于接 mail.tm / 自建服务）：
        GET {base}/messages?address=<addr>   → [{"id","subject","from","to","body","date"}]
        GET {base}/messages/{id}             → 同上单条
    返回体字段名可用 - 或 _ 连接，解析时两种都认。
    """

    def __init__(self, base: str, api_key: str = ""):
        self.base = base.rstrip("/")
        self.api_key = api_key

    def _get(self, path: str, **params) -> list[dict]:
        headers = {}
        if self.api_key:
            headers["authorization"] = f"Bearer {self.api_key}"
        try:
            resp = requests.get(f"{self.base}{path}", params=params, headers=headers, timeout=30)
            resp.raise_for_status()
        except Exception as exc:
            raise MailboxError(f"邮箱 API 请求失败: {exc}") from exc

        data = resp.json()
        if isinstance(data, dict):
            for key in ("messages", "items", "data", "results"):
                if isinstance(data.get(key), list):
                    return data[key]
            return [data]
        if isinstance(data, list):
            return data
        return []

    def wait_for(self, address: str, timeout: float = 120.0, since: Optional[datetime] = None) -> Optional[Mail]:
        address = address.lower()
        deadline = time.time() + timeout
        while time.time() < deadline:
            try:
                for item in self._get("/messages", address=address):
                    to = _pick(item, "to", "recipient", "address") or address
                    if address not in str(to).lower():
                        continue
                    mail = Mail(
                        subject=str(_pick(item, "subject") or ""),
                        sender=str(_pick(item, "from", "sender") or ""),
                        to=str(to),
                        body=str(_pick(item, "body", "text", "content", "html") or ""),
                        date=_parse_date(_pick(item, "date", "created_at", "createdAt")),
                        uid=str(_pick(item, "id") or ""),
                    )
                    if since and mail.date and mail.date.replace(tzinfo=None) < since:
                        continue
                    return mail
            except MailboxError:
                pass
            time.sleep(4)
        return None


def _pick(d: dict, *keys: str):
    """从 dict 里按多个候选键取值，兼容 - 与 _ 命名。"""
    for k in keys:
        if k in d:
            return d[k]
        alt = k.replace("_", "-")
        if alt in d:
            return d[alt]
    return None


def _parse_date(v) -> datetime:
    if isinstance(v, datetime):
        return v
    if isinstance(v, (int, float)):
        try:
            return datetime.fromtimestamp(v)
        except Exception:
            return datetime.now()
    if isinstance(v, str) and v:
        for fmt in ("%Y-%m-%dT%H:%M:%S", "%Y-%m-%d %H:%M:%S", "%a, %d %b %Y %H:%M:%S %z"):
            try:
                return datetime.strptime(v[:19] if "T" in v else v, fmt)
            except Exception:
                continue
    return datetime.now()


def _parse(raw: bytes, uid: str) -> Optional[Mail]:
    try:
        msg = email.message_from_bytes(raw)
    except Exception:
        return None

    subject = _decode_header(msg.get("Subject", ""))
    sender = _decode_header(msg.get("From", ""))
    to = _decode_header(msg.get("To", ""))
    date_hdr = msg.get("Date", "")
    try:
        date = email.utils.parsedate_to_datetime(date_hdr).replace(tzinfo=None)
    except Exception:
        date = datetime.now()

    body_parts: list[str] = []
    if msg.is_multipart():
        for part in msg.walk():
            ctype = part.get_content_type()
            if ctype in ("text/plain", "text/html"):
                try:
                    payload = part.get_payload(decode=True)
                    if payload:
                        body_parts.append(payload.decode(part.get_content_charset() or "utf-8", "ignore"))
                except Exception:
                    continue
    else:
        try:
            payload = msg.get_payload(decode=True)
            if payload:
                body_parts.append(payload.decode(msg.get_content_charset() or "utf-8", "ignore"))
        except Exception:
            pass

    return Mail(subject=subject, sender=sender, to=to, body="\n".join(body_parts), date=date, uid=uid)


def _decode_header(v: str) -> str:
    if not v:
        return ""
    out: list[str] = []
    for chunk, enc in decode_header(v):
        if isinstance(chunk, bytes):
            try:
                out.append(chunk.decode(enc or "utf-8", "ignore"))
            except Exception:
                out.append(chunk.decode("utf-8", "ignore"))
        else:
            out.append(chunk)
    return "".join(out)


def extract_code(mail: Mail) -> Optional[str]:
    """从邮件里提取 6 位验证码。

    优先看主题，主题里通常直接放码；再看正文。
    只认独立成词的 6 位数字，避免把年份、订单号当验证码。
    """
    for text in (mail.subject, mail.body):
        if not text:
            continue
        for m in CODE_RE.finditer(text):
            code = m.group(1)
            # 排除明显的非验证码：年份、全同数字
            if code.startswith(("19", "20")) and len(code) == 6:
                continue
            if len(set(code)) == 1:
                continue
            return code
    return None


def extract_link(mail: Mail) -> Optional[str]:
    """从邮件里提取验证链接（部分配置发链接而非验证码）。"""
    text = f"{mail.subject}\n{mail.body}"
    m = LINK_RE.search(text)
    if m:
        return m.group(0).rstrip(".,;)")
    m = ANY_LINK_RE.search(text)
    if m:
        return m.group(0).rstrip(".,;)")
    return None


def build_mailbox(cfg) -> Mailbox:
    """按配置构造收信器。"""
    if cfg.mail_mode == "api":
        return APIMailbox(cfg.mail_api_base, cfg.mail_api_key)
    if cfg.mail_mode == "imap":
        return IMAPMailbox(cfg.imap_host, cfg.imap_port, cfg.imap_user, cfg.imap_pass)
    raise MailboxError(f"未知 mail_mode: {cfg.mail_mode}")
