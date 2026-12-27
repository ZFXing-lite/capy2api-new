"""capyreg 命令行入口。

命令：
    doctor              环境自检（不注册）
    register            批量注册
    import              把已注册的账号导入网关

示例：
    python -m capyreg doctor --mail-domain example.com --imap-host imap.example.com \\
        --imap-user box@example.com --imap-pass ***
    python -m capyreg register -n 5 --mail-domain example.com ... \\
        --gateway-url http://127.0.0.1:7864 --gateway-admin adm_xxx --auto-import
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

from .config import Config
from .registrar import Registrar, doctor


def build_config(args) -> Config:
    cfg = Config()
    cfg.mail_mode = args.mail_mode
    cfg.imap_host = args.imap_host or ""
    cfg.imap_port = args.imap_port
    cfg.imap_user = args.imap_user or ""
    cfg.imap_pass = args.imap_pass or ""
    cfg.mail_api_base = args.mail_api_base or ""
    cfg.mail_api_key = args.mail_api_key or ""
    cfg.mail_domain = args.mail_domain or ""

    cfg.headless = not args.headful
    cfg.chrome_path = args.chrome_path
    cfg.account_timeout = args.timeout

    cfg.min_interval = args.min_interval
    cfg.max_interval = args.max_interval
    cfg.concurrency = args.concurrency

    if args.proxy:
        cfg.proxies = [p.strip() for p in args.proxy.split(",") if p.strip()]
    elif args.proxy_file:
        text = Path(args.proxy_file).read_text(encoding="utf-8")
        cfg.proxies = [ln.strip() for ln in text.splitlines() if ln.strip() and not ln.startswith("#")]

    cfg.auto_import = args.auto_import
    cfg.gateway_url = args.gateway_url
    cfg.gateway_admin = args.gateway_admin or ""
    cfg.output_dir = args.output
    return cfg


def cmd_doctor(args) -> int:
    cfg = build_config(args)
    report = doctor(cfg)
    print(json.dumps(report, indent=2, ensure_ascii=False))
    return 0 if report["ok"] else 1


def cmd_register(args) -> int:
    cfg = build_config(args)

    problems = cfg.validate()
    if problems:
        print("配置有问题：", file=sys.stderr)
        for p in problems:
            print(f"  - {p}", file=sys.stderr)
        return 2

    print(f"开始注册 {args.count} 个账号")
    print(f"  收信模式: {cfg.mail_mode}  域名: {cfg.mail_domain}")
    print(f"  间隔: {cfg.min_interval:.0f}~{cfg.max_interval:.0f} 秒")
    print(f"  出口: {len(cfg.proxies)} 个" if cfg.proxies else "  出口: 直连（不推荐批量）")
    print(f"  输出: {cfg.output_dir}")
    print(f"  入池: {'开' if cfg.auto_import else '关'}")
    print()

    def progress(result, done, total):
        status = "OK  " if result.ok else "FAIL"
        line = f"[{done}/{total}] {status} {result.email or '-'} ({result.ms}ms)"
        if not result.ok:
            line += f"  stage={result.stage}  {result.error}"
        print(line, flush=True)

    reg = Registrar(cfg)
    try:
        summary = reg.run(args.count, progress=progress)
    except KeyboardInterrupt:
        print("\n已中断。已成功的账号已落盘，可直接用 import 命令导入。")
        return 130

    print()
    print(json.dumps(summary, indent=2, ensure_ascii=False))
    return 0 if summary["ok"] > 0 else 1


def cmd_import(args) -> int:
    """把落盘的账号导入网关（注册时没开 auto-import 的情况）。"""
    import requests

    path = Path(args.file)
    if not path.exists():
        print(f"文件不存在: {path}", file=sys.stderr)
        return 2

    data = json.loads(path.read_text(encoding="utf-8"))
    if isinstance(data, dict):
        data = [data]

    url = args.gateway_url.rstrip("/") + "/admin/accounts"
    headers = {
        "authorization": f"Bearer {args.gateway_admin}",
        "content-type": "application/json",
    }

    ok = 0
    for item in data:
        email = item.get("email", "")
        body = {
            "name": email.split("@")[0] or f"acct-{ok}",
            "cookie": item.get("cookie", ""),
            "proxy": item.get("proxy", ""),
            "note": f"imported {item.get('created_at', '')}",
        }
        if not body["cookie"]:
            print(f"SKIP {email}: 没有 cookie")
            continue
        try:
            resp = requests.post(url, headers=headers, json=body, timeout=60)
            if resp.status_code == 200:
                ok += 1
                print(f"OK   {email}")
            else:
                print(f"FAIL {email}: HTTP {resp.status_code} {resp.text[:160]}")
        except Exception as exc:  # noqa: BLE001
            print(f"FAIL {email}: {exc}")

    print(f"\n导入完成: {ok}/{len(data)}")
    return 0 if ok else 1


def cmd_proxy_check(args) -> int:
    """批量预检出口是否被 Cloudflare 挑战。"""
    from .egress import load_proxies, quick_check

    proxies = []
    if args.proxy:
        proxies = [p.strip() for p in args.proxy.split(",") if p.strip()]
    elif args.proxy_file:
        proxies = load_proxies(args.proxy_file)

    if not proxies:
        print("没有提供代理；测试直连")
        proxies = [""]

    results = quick_check(proxies)
    ok = sum(1 for r in results if r["ok"])
    for r in results:
        mark = "OK  " if r["ok"] else "FAIL"
        print(f"{mark} {r['endpoint']:<40} {r['ms']:>5}ms  {r['reason']}")
    print(f"\n可用 {ok}/{len(results)}")
    return 0 if ok else 1


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(
        prog="capyreg",
        description="capy2api 注册机：批量注册 Capy 账号并导入网关",
    )
    sub = parser.add_subparsers(dest="command", required=True)

    def add_common(p):
        p.add_argument("--mail-mode", choices=["imap", "api"], default="imap")
        p.add_argument("--mail-domain", help="收信域（必须是自有 catch-all）")
        p.add_argument("--imap-host")
        p.add_argument("--imap-port", type=int, default=993)
        p.add_argument("--imap-user")
        p.add_argument("--imap-pass")
        p.add_argument("--mail-api-base")
        p.add_argument("--mail-api-key")
        p.add_argument("--headful", action="store_true", help="显示浏览器窗口（调试用）")
        p.add_argument("--chrome-path", help="Chrome 可执行文件路径")
        p.add_argument("--timeout", type=int, default=180, help="单账号超时秒数")
        p.add_argument("--min-interval", type=float, default=90.0)
        p.add_argument("--max-interval", type=float, default=180.0)
        p.add_argument("--concurrency", type=int, default=1)
        p.add_argument("--proxy", help="逗号分隔的代理列表")
        p.add_argument("--proxy-file", help="每行一个代理")
        p.add_argument("--output", default="./accounts")
        p.add_argument("--gateway-url", default="http://127.0.0.1:7864")
        p.add_argument("--gateway-admin", help="网关管理口令")
        p.add_argument("--auto-import", action="store_true", help="注册成功后自动入池")

    d = sub.add_parser("doctor", help="环境自检")
    add_common(d)
    d.set_defaults(func=cmd_doctor)

    r = sub.add_parser("register", help="批量注册")
    add_common(r)
    r.add_argument("-n", "--count", type=int, default=1, help="注册数量")
    r.set_defaults(func=cmd_register)

    pc = sub.add_parser("proxy-check", help="预检出口是否被 Cloudflare 挑战")
    pc.add_argument("--proxy", help="逗号分隔的代理列表")
    pc.add_argument("--proxy-file", help="每行一个代理")
    pc.set_defaults(func=cmd_proxy_check)

    i = sub.add_parser("import", help="把落盘账号导入网关")
    i.add_argument("--file", required=True, help="accounts.json 或单账号 json")
    i.add_argument("--gateway-url", default="http://127.0.0.1:7864")
    i.add_argument("--gateway-admin", required=True)
    i.set_defaults(func=cmd_import)

    args = parser.parse_args(argv)
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main())
