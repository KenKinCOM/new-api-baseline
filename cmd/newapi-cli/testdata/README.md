# e2e 回归测试（33 项）

两个脚本，不需要联网、不碰真实实例的数据：

| 文件 | 作用 |
|---|---|
| `e2e_mock_server.py` | 记录型 mock 服务器，每个请求追加到 `reqs.jsonl`，按路径返回预设响应（含 500、非 JSON、i18n message 对象、空列表、超宽行、慢响应） |
| `e2e_run.py` | 测试驱动：跑 33 项断言，输出 PASS/FAIL 与分组汇总 |

## 怎么跑

```bash
# 1) 起 mock（占 18888，日志默认 /tmp/cli_test/reqs.jsonl）
mkdir -p /tmp/cli_test && : > /tmp/cli_test/reqs.jsonl
python3 cmd/newapi-cli/testdata/e2e_mock_server.py 18888 &

# 2) 编译被测二进制
make build-cli        # 或 GOWORK=off go build -o /root/.local/bin/newapi-cli ./cmd/newapi-cli

# 3) 跑测试
python3 cmd/newapi-cli/testdata/e2e_run.py
```

`CLI_TEST_LOG` / `CLI_TEST_RESULT` 可覆盖日志与结果文件路径。
A 组需要本机有跑着的实例与 `/tmp/.vsc_pw`；其余三组只依赖 mock。

## 四组断言

| 组 | 内容 | 项数 |
|---|---|---|
| A 只读全覆盖 | login/whoami/health/status/channels/channel/users/user/tokens/logs/pricing/models/raw 逐个跑真实例 | 13 |
| B 错误路径 | 假令牌 401、不可达 base 不 panic、未知命令 exit=2、缺参数、raw 拒绝 DELETE、raw 非法 body | 7 |
| C 双闸 | 对 mock 跑 dry-run 断言**请求数 = 0**；`--yes` 断言收到 1 个 POST 且 body 正确；Authorization 头注入 | 6 |
| D 脏数据解析 | 500 且剥 HTML 标签、i18n message 对象渲染、非 JSON、空列表、超宽行截断、超时拦截、全局参数后置 | 7 |

## 这组测试抓到过什么

1. `newapi logs --size 2 --json` 报 `flag provided but not defined` —— 全局参数必须放子命令前（已修：`extractGlobalFlags`）。
2. `raw POST /x --body {...}` 的 body 被当成位置参数丢掉 —— Go flag 在第 1 个非 flag 参数处停止解析（已修：手工提取 `--body`）。

两次都是「参数位置」类缺陷，靠肉眼读代码看不出来，只有真跑才暴露。
