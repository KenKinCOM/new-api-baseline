#!/usr/bin/env python3
"""newapi-cli 端到端测试驱动。

A 组 只读全覆盖（真实例 127.0.0.1:3000）
B 组 错误路径
C 组 dry-run / --yes 双闸（mock 记录请求，验证 dry-run 零请求）
D 组 脏数据解析（mock 返回 500 / 非 JSON / i18n message 对象 / 空列表 / 超宽行）
"""
import json, os, subprocess, sys, time

CLI = "/root/.local/bin/newapi-cli"
REAL = "http://127.0.0.1:3000"
MOCK = "http://127.0.0.1:18888"
LOG = os.environ.get("CLI_TEST_LOG", "/tmp/cli_test/reqs.jsonl")
PW = "/tmp/.vsc_pw"

results = []

def run(args, stdin_data=None, timeout=30):
    p = subprocess.run([CLI] + args, input=stdin_data, capture_output=True, text=True, timeout=timeout)
    return p.returncode, (p.stdout or "").strip(), (p.stderr or "").strip()

def check(group, name, ok, detail):
    results.append((group, name, ok, detail))
    print(f"{'PASS' if ok else 'FAIL'}  [{group}] {name}  ::  {detail[:150]}")

def reqs():
    if not os.path.exists(LOG):
        return []
    return [json.loads(l) for l in open(LOG, encoding="utf-8") if l.strip()]

def clear_reqs():
    open(LOG, "w").close()

# ---------------------------------------------------------------- A 组
tok = ""
if os.path.exists(PW):
    code, out, err = run(["--base", REAL, "login", "--user", "root", "--password-stdin"],
                         stdin_data=open(PW).read())
    check("A", "login 真实例", code == 0 and "登录成功" in out, f"exit={code} {out[:80] or err[:80]}")
    # 从缓存读回令牌，避免再登录一次（限流 20 次/20 分钟）
    try:
        tok = json.load(open(os.path.expanduser("~/.newapi/token.json")))["token"]
    except Exception:
        tok = ""
else:
    check("A", "login 真实例", False, "/tmp/.vsc_pw 不存在")

RO = [
    ("whoami", ["whoami"], "用户"),
    ("health", ["health"], "healthz"),
    ("status", ["status"], "HeaderNavModules"),
    ("channels", ["channels", "--size", "3"], "id"),
    ("channel 1", ["channel", "1"], "base_url"),
    ("users", ["users", "--size", "2"], "username"),
    ("user 1", ["user", "1"], "username"),
    ("tokens", ["tokens", "--size", "3"], "id"),
    ("logs", ["logs", "--size", "3"], "id"),
    ("pricing", ["pricing"], "model_name"),
    ("models", ["models"], ""),
    ("raw", ["raw", "GET", "/api/user/self"], "username"),
]
for name, args, expect in RO:
    code, out, err = run(args)
    hay = (out + err).lower()
    ok = code == 0 and (expect == "" or expect.lower() in hay)
    check("A", f"只读 {name}", ok, f"exit={code} len={len(out)} {'含' + expect if expect and expect.lower() in hay else ''}")

# ---------------------------------------------------------------- B 组
code, out, err = run(["--token", "nap_deadbeef", "whoami"])
check("B", "假令牌 401", code != 0 and "401" in (out + err), f"exit={code} {err[:80]}")

code, out, err = run(["--base", REAL, "--token", "", "whoami"])
check("B", "空令牌（回落到缓存）", code == 0, f"exit={code}")

code, out, err = run(["--base", "http://127.0.0.1:9", "--token", "x", "whoami"])
check("B", "不可达 base 不 panic", code != 0 and "panic" not in (out + err).lower(), f"exit={code} {err[:70]}")

code, out, err = run(["nosuchcmd"])
check("B", "未知命令 exit=2", code == 2 and "未知命令" in err, f"exit={code}")

code, out, err = run(["channel"])
check("B", "channel 缺参数 exit=1", code == 1 and "用法" in err, f"exit={code}")

code, out, err = run(["raw", "DELETE", "/api/x"])
check("B", "raw 拒绝 DELETE", code == 1 and "GET / POST" in err, f"exit={code}")

code, out, err = run(["raw", "POST", "/api/x", "--body", "{bad json"])
check("B", "raw 非法 body", code == 1 and "JSON" in err, f"exit={code}")

# ---------------------------------------------------------------- C 组
clear_reqs()
code, out, err = run(["--base", MOCK, "--token", "t", "user-quota", "1", "--delta", "500"])
n = len(reqs())
check("C", "user-quota dry-run 零请求", code == 0 and "DRY-RUN" in out and n == 0,
      f"exit={code} 请求数={n} 输出={out.splitlines()[0] if out else err[:60]}")

code, out, err = run(["--base", MOCK, "--token", "t", "user-quota", "1", "--delta", "500", "--yes"])
rs = reqs()
ok = (code == 0 and len(rs) == 1 and rs[0]["method"] == "POST"
      and rs[0]["path"].startswith("/api/user/manage") and '"value":500' in rs[0]["body"].replace(" ", ""))
check("C", "user-quota --yes 发一次 POST", ok,
      f"exit={code} 请求数={len(rs)} body={rs[0]['body'] if rs else '-'}")

clear_reqs()
code, out, err = run(["--base", MOCK, "--token", "t", "channel-status", "1", "--disable"])
check("C", "channel-status dry-run 零请求", code == 0 and len(reqs()) == 0,
      f"exit={code} 请求数={len(reqs())}")

code, out, err = run(["--base", MOCK, "--token", "t", "channel-status", "1", "--enable", "--yes"])
rs = reqs()
ok = code == 0 and len(rs) == 1 and '"status":1' in rs[0]["body"].replace(" ", "")
check("C", "channel-status --enable 发一次 POST", ok, f"exit={code} 请求数={len(rs)} body={rs[0]['body'] if rs else '-'}")

code, out, err = run(["--base", MOCK, "--token", "t", "channel-status", "1"])
check("C", "--enable/--disable 都缺时报错", code == 2, f"exit={code} {err[:70]}")

# 关键：Bearer 头是否真带上
clear_reqs()
run(["--base", MOCK, "--token", "secret-token-xyz", "whoami"])
rs = reqs()
check("C", "Authorization 头注入", bool(rs) and rs[0]["auth"] == "Bearer secret-token-xyz",
      f"auth={rs[0]['auth'] if rs else '-'}")

# ---------------------------------------------------------------- D 组
code, out, err = run(["--base", MOCK, "--token", "t", "raw", "GET", "/api/error500"])
ok = code != 0 and "500" in (out + err) and "服务器炸了" in (out + err)
check("D", "500 且剥 HTML 标签", ok, f"exit={code} {(err or out)[:90]}")

code, out, err = run(["--base", MOCK, "--token", "t", "raw", "GET", "/api/objmsg"])
ok = code != 0 and "log:read" in (out + err) and "ACCESS_TOKEN_SCOPE_DENIED" in (out + err)
check("D", "i18n message 对象渲染", ok, f"exit={code} {(err or out)[:90]}")

code, out, err = run(["--base", MOCK, "--token", "t", "raw", "GET", "/api/plain"])
check("D", "非 JSON 响应", code == 0 and "OK" in out, f"exit={code} out={out[:40]}")

code, out, err = run(["--base", MOCK, "--token", "t", "raw", "GET", "/api/empty"])
ok = code == 0 and ("0 行" in out or "items" in out.lower() or "total" in out.lower())
check("D", "空列表不报错", ok, f"exit={code} out={out.replace(chr(10),' ')[:70]}")

code, out, err = run(["--base", MOCK, "--token", "t", "raw", "GET", "/api/wide"])
lines = [l for l in out.splitlines() if l.strip()]
maxlen = max((len(l) for l in lines), default=0)
ok = code == 0 and maxlen < 600 and "…" in out
check("D", "超长字段被截断", ok, f"exit={code} 最长行={maxlen} 含省略号={'…' in out}")

code, out, err = run(["--base", MOCK, "--token", "t", "--timeout", "1s", "raw", "GET", "/api/slow"])
check("D", "超时被 --timeout 拦截", code != 0 and ("timeout" in (out + err).lower() or "deadline" in (out + err).lower()),
      f"exit={code} {(err or out)[:80]}")

code, out, err = run(["--base", MOCK, "--token", "t", "logs", "--size", "2", "--json"])
ok = code == 0 and out.startswith("{")
check("D", "全局参数置于子命令之后", ok, f"exit={code} out={out[:40]}")

# ---------------------------------------------------------------- 汇总
print("\n" + "=" * 70)
by = {}
for g, n, ok, d in results:
    by.setdefault(g, []).append(ok)
for g in sorted(by):
    print(f"{g} 组: {sum(by[g])}/{len(by[g])} 通过")
bad = [(g, n, d) for g, n, ok, d in results if not ok]
print(f"合计 {len(results)} 项，失败 {len(bad)} 项")
for g, n, d in bad:
    print(f"  FAIL [{g}] {n} :: {d}")
json.dump([{"group": g, "name": n, "ok": ok, "detail": d} for g, n, ok, d in results],
          open(os.environ.get("CLI_TEST_RESULT", "/tmp/cli_test/result.json"), "w", encoding="utf-8"), ensure_ascii=False, indent=2)
