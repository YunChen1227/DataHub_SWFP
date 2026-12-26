#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""直连税友（惠众 /hzservice/sy/tax，税票数据查询-包年）查询发票数据。

协议以本仓 internal/infrastructure/upstream/sy.go 与测试环境实测为准：
  POST 完整业务地址
  Header: Content-Type / X-AppId / X-Token
  Body:   顶层平铺 identityId / type / authTimeBeg / authTimeEnd / authCode
  成功:   {"code":"SYS200"|"200", "msg":"...", "orderNo":"...", "data":{...}}

发票查询把 type 设为 "2"。生产环境要求出口 IP 已加入惠众白名单。

用法：
  export SY_APP_ID=...
  export SY_TOKEN=...
  export SY_AUTH_CODE=gckj
  python3 examples/shuiyou_invoice_query.py 91440300MA5F0M1Y40
"""

from __future__ import annotations

import json
import os
import sys
import urllib.error
import urllib.request
from datetime import date


BASE_URL = os.environ.get(
    "SY_BASE_URL", "https://api.huizhongcredit.com/hzservice/sy/tax"
)
APP_ID = os.environ.get("SY_APP_ID", "")
TOKEN = os.environ.get("SY_TOKEN", "")
AUTH_CODE = os.environ.get("SY_AUTH_CODE", "gckj")
AUTH_TIME_BEG = os.environ.get("SY_AUTH_TIME_BEG", "2020-01-01")
AUTH_TIME_END = os.environ.get("SY_AUTH_TIME_END", date.today().isoformat())
TIMEOUT = int(os.environ.get("SY_TIMEOUT", "30"))

SUCCESS_CODES = {"200", "0", "000000", "SYS200"}
EMPTY_CODES = {"404", "A03002", "SYS404"}


def query_invoice(identity_id: str) -> dict:
    if not APP_ID or not TOKEN:
        raise SystemExit("请先设置环境变量 SY_APP_ID 和 SY_TOKEN")

    payload = {
        "identityId": identity_id,  # 统一社会信用代码 / 纳税人识别号
        "type": "2",  # 1=仅税务, 2=仅发票, 3=票+税
        "authTimeBeg": AUTH_TIME_BEG,
        "authTimeEnd": AUTH_TIME_END,
        "authCode": AUTH_CODE,
    }
    req = urllib.request.Request(
        BASE_URL,
        data=json.dumps(payload, ensure_ascii=False).encode("utf-8"),
        headers={
            "Content-Type": "application/json; charset=UTF-8",
            "X-AppId": APP_ID,
            "X-Token": TOKEN,
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=TIMEOUT) as resp:
            raw = resp.read()
            http_status = resp.status
    except urllib.error.HTTPError as e:
        raw = e.read()
        http_status = e.code

    text = raw.decode("utf-8", "replace")
    try:
        body = json.loads(text)
    except json.JSONDecodeError as e:
        raise SystemExit(f"HTTP {http_status} 返回非 JSON: {text[:300]}") from e

    # 真实服务器是平铺结构；文档旧版可能外包一层 result。
    if isinstance(body.get("result"), dict) and body["result"].get("code"):
        body = body["result"]
    body["_httpStatus"] = http_status
    return body


def is_success(body: dict) -> bool:
    code = str(body.get("code") or "")
    data = body.get("data")
    if code not in SUCCESS_CODES:
        return False
    if not isinstance(data, dict) or not data:
        return False
    if data.get("success") is False:
        return False
    return True


def main() -> None:
    identity_id = sys.argv[1] if len(sys.argv) > 1 else os.environ.get("SY_IDENTITY_ID", "")
    if not identity_id:
        raise SystemExit("用法: python3 examples/shuiyou_invoice_query.py <统一社会信用代码>")

    body = query_invoice(identity_id)
    code = str(body.get("code") or "")
    print(json.dumps(body, ensure_ascii=False, indent=2))

    if is_success(body):
        data = body["data"]
        invoice_lists = ("kphzxxList", "syKphzxxList", "xyKphzxxList", "khxsdqxxList")
        print("\n# 查得发票维度", file=sys.stderr)
        for name in invoice_lists:
            items = data.get(name)
            n = len(items) if isinstance(items, list) else 0
            print(f"# {name}: {n} 条", file=sys.stderr)
        return

    if code in EMPTY_CODES or (code in SUCCESS_CODES and not body.get("data")):
        raise SystemExit(f"查无数据: code={code} msg={body.get('msg')}")
    raise SystemExit(f"调用失败: HTTP {body.get('_httpStatus')} code={code} msg={body.get('msg')}")


if __name__ == "__main__":
    main()
