# newapi-cli

## 一、这是什么，与官方的关系

`newapi-cli` 是本仓库内新增的一个独立命令行客户端（源码：`cmd/newapi-cli/main.go`），
用标准库直接调用服务端的 `/api/*` 管理接口，把常用查询结果渲染成终端表格。
它不是一个新的服务，也不改服务端行为：权限、审计、二次验证全部还是服务端原有的那套。

与上游官方的关系：

- 官方 New API 主程序**没有**通用管理 CLI。
- 唯一自带的是 `new-api plugin lint|test`（`main.go:52` 分派到 `pkg/jsplugin/cli.go`），
  只做两件事：校验一个 JS 插件源码能否编译通过（`lint`），以及用 golden fixture
  回放插件逻辑（`test <plugin.js> --fixture <fixture.json>`）。它不涉及任何 HTTP 接口，
  与本 CLI 没有交集。
- 本 CLI 是新增文件，未修改 `middleware/`、`controller/`、`router/` 下任何鉴权代码；
  它只是这些接口的又一个调用方，和浏览器前端走同一套 `Authorization: Bearer` 鉴权。

## 二、子命令表

已实现的 13 个命令（读操作全部只用 GET；写命令见第四节）：

| 命令 | 用途 | 目标路由 | 所需 scope |
|---|---|---|---|
| `login [--user U] [--password-stdin]` | 登录取令牌，缓存到 `~/.newapi/token.json`（0600） | `POST /api/user/login` | 无（匿名接口） |
| `whoami` | 当前身份、分组、余额 | `GET /api/user/self` | `profile:read` |
| `health` | 存活/就绪探针 | `GET /api/healthz`、`GET /api/readyz` | 无（匿名探针） |
| `status` | 公共配置摘要 | `GET /api/status` | 无（匿名接口） |
| `channels [--page N] [--size N]` | 渠道列表 | `GET /api/channel/` | `channel:read`（Casbin 派生） |
| `channel <id>` | 渠道详情 | `GET /api/channel/:id` | `channel:read`（Casbin 派生） |
| `users [--page N] [--size N]` | 用户列表 | `GET /api/user/` | `user:read` |
| `user <id>` | 用户详情 | `GET /api/user/:id` | `user:read` |
| `tokens [--page N] [--size N]` | 渠道令牌列表 | `GET /api/token/` | `api_key:read` |
| `logs [--page N] [--size N] [--type T] [--model M]` | 消费日志 | `GET /api/log/` | `log:read` |
| `pricing` | 模型计价 | `GET /api/pricing` | 任意有效 scoped 令牌（该路由声明为 any） |
| `models` | 当前账号可用模型 | `GET /api/models` | `profile:read` |
| `raw <METHOD> <PATH> [--body JSON]` | 任意 GET/POST 兜底 | 由调用方指定 | 取决于目标路由自身规则 |

全局参数（在命令之前）：`--base URL`、`--token TOKEN`、`--json`、`--timeout 20s`。

令牌来源优先级：`--token` > 环境变量 `NEWAPI_TOKEN` > `login` 写入的缓存。
`--base` 缺省时取缓存里的地址，仍为空则用 `http://127.0.0.1:3000`。

注意上表的 scope 是**令牌侧**的门槛，不等于放行：路由自己还挂着 `UserAuth`/`AdminAuth`
与 Casbin `RequirePermission`，令牌 scope 通过后仍要账号角色允许（例如 `channels`
还需要账号本身具备 `channel:read` 对应的角色权限）。

## 三、鉴权四层

### 1. 管理接口 `/api/*`：Authorization Bearer，两种凭据

所有面板路由都从同一个请求头取凭据：`Authorization: Bearer <凭据>`，
解析见 `middleware/auth.go` 的 `classifyDashboardCredential`。正式凭据两类，另有一条老式令牌兼容分支：

| 凭据 | 形状 | 判定 |
|---|---|---|
| 登录会话令牌 | `login` 返回的 `access_token`，不回显前缀 | 能解析成内部会话身份，走登录会话校验 |
| 个人访问令牌（PAT） | 以 `nap_` 开头（`model/user_access_token.go:17` `AccessTokenPrefix = "nap_"`） | 按 SHA-256 指纹查 `user_access_tokens` |
| 老式访问令牌 | 不带 `nap_` 前缀 | 走 `model.ValidateAccessToken` 兼容分支 |

第三类（老式令牌）在源码里是**直接放行**的：`middleware/auth.go:297-298` 在
`lookup.legacy` 为真时 `return true`，不参与任何路由 scope 判定。这是兼容遗留行为，
不是推荐用法；新集成一律用 `nap_` 前缀的 PAT。

### 2. PAT 的 scope 强制

PAT 携带一组 `resource:action` 形式的 scope。每条面板路由必须在
`middleware/access_token_routes.go` 的静态表里被声明，或被
`DeclareAccessTokenPermissionRoute` 在注册路由时声明（Casbin 路由走这条，
见 `router/channel-router.go:23`）。未声明的路由**fail closed**：

| 情形 | HTTP | code |
|---|---|---|
| 路由没有声明任何令牌规则 | 403 | `ACCESS_TOKEN_ROUTE_UNDECLARED` |
| 路由要求某 scope，令牌没有 | 403 | `ACCESS_TOKEN_SCOPE_DENIED`（消息里带 `{{scope}}`） |
| 路由声明为 session-only，却用 PAT 调用 | 403 | `AUTH_SESSION_REQUIRED` |
| 路由声明为 any | — | 任何有效 scoped PAT 均可过 |

判定代码：`middleware/auth.go:289-315` 的 `enforceAccessTokenRoute`。

**29 个静态 scope（按资源分组，逐条来自 `middleware/access_token_routes.go` 与
`service/access_token_scope.go` 的 `accessTokenStaticResources`）**

个人（personal，`minRole = 普通用户`）：

| # | scope | 授权范围 |
|---|---|---|
| 1 | `profile:read` | 查看本人资料、分组、可用模型、`/api/models` |
| 2 | `profile:write` | 修改显示名与个人设置 |
| 3 | `api_key:read` | 查看令牌及其设置（不含完整 key） |
| 4 | `api_key:write` | 新建/修改/删除令牌 |
| 5 | `api_key:reveal` | 查看完整令牌 key（`POST /api/token/:id/key`、`/api/token/batch/keys`） |
| 6 | `usage:read` | 查看本人消费日志、统计、任务、审计 |
| 7 | `wallet:read` | 查看余额、充值记录、订阅、返利 |
| 8 | `wallet:write` | 充值、订阅支付、签到、返利转移 |
| 9 | `account_security:read` | 查看 Passkey / 二次验证 / 登录绑定状态 |
| 10 | `account_security:write` | 改密码、二次验证设置、解绑、删号等需安全验证的动作 |

管理（admin，`minRole = 管理员`）：

| # | scope | 授权范围 |
|---|---|---|
| 11 | `user:read` | 查看用户、登录绑定、权限设置 |
| 12 | `user:write` | 创建/修改/禁用/删除用户，重置其安全设置 |
| 13 | `billing:read` | 查看全部充值记录、订阅计划、用户订阅 |
| 14 | `billing:write` | 完成充值订单、管理订阅计划与用户订阅 |
| 15 | `model:read` | 查看模型与供应商、预览上游同步 |
| 16 | `model:write` | 编辑模型与供应商、执行上游同步 |
| 17 | `deployment:read` | 查看部署与价格估算 |
| 18 | `deployment:write` | 创建/修改/删除部署、测试连接 |
| 19 | `log:read` | 查看所有用户的消费日志、统计、任务 |
| 20 | `redemption:read` | 查看兑换码 |
| 21 | `redemption:write` | 新建/修改/删除兑换码 |
| 22 | `group:read` | 查看分组与预填分组 |
| 23 | `group:write` | 新建/修改/删除预填分组 |

系统（system，`minRole = 超级管理员`）：

| # | scope | 授权范围 |
|---|---|---|
| 24 | `option:read` | 查看系统设置、自定义 OAuth、价格同步源 |
| 25 | `option:write` | 修改系统设置、自定义 OAuth、价格同步 |
| 26 | `plugin:read` | 查看已安装的任务插件及其配置 |
| 27 | `plugin:write` | 安装、配置、测试、移除任务插件 |
| 28 | `ops:read` | 查看性能、系统任务、系统信息 |
| 29 | `ops:write` | 执行与管理系统维护任务和性能设置 |

**另有 7 个由 Casbin 权限派生的 scope**（不在上述 29 条静态表内，但同样是合法
scope，由 `DeclareAccessTokenPermissionRoute` 在路由注册时声明；`service/authz/resources_channel.go`
与 `resources_audit.go`、`resources_task_plugin.go` 定义）：

| scope | 声明位置 | 说明 |
|---|---|---|
| `channel:read` | `router/channel-router.go` | 渠道读（`/api/channel/`、`/api/channel/:id` 等） |
| `channel:operate` | 同上 | 测渠道、刷余额、启停渠道 |
| `channel:write` | 同上 | 改非敏感设置（模型、分组、路由规则） |
| `channel:sensitive_write` | 同上 | 新建渠道、改 key / base URL / 覆盖项 |
| `channel:secret_view` | `middleware/access_token_routes.go:213` | 查看完整渠道 key（需二次验证，见第 3 层） |
| `audit:read` | `router/api-router.go` | 查看审计日志 |
| `task_plugin:bind` | `router/api-router.go`（`GET /api/task_plugin_options`） | 绑定任务插件 |

因此按源码清点：静态 29 + Casbin 派生 7 = **36 个合法 scope**，这也是超级管理员
调用 `GET /api/user/access_tokens/catalog` 时应看到的全集（该结论由源码清点得出，
本次未在运行实例上逐条核对目录响应）。

PAT 的其它硬性约束（`service/access_token_scope.go`、`controller/access_token.go`）：

- 每人最多 20 个（`AccessTokenMaxPerUser = 20`，超限报 `ACCESS_TOKEN_LIMIT`）。
- 目录接口返回 `default_expiry_days: 30`，这只是前端建议值；创建时传
  `expires_at: 0` 表示**永不过期**（`model.ExpiresAt > 0 && <= now` 才算过期），
  传非 0 则必须至少 1 小时后。
- 申请 scope 时会先做「是否可授予」校验：不可授予报 `ACCESS_TOKEN_SCOPE_FORBIDDEN`，
  不存在报 `ACCESS_TOKEN_SCOPE_INVALID`。

**session-only 路由（PAT 一律 403 `AUTH_SESSION_REQUIRED`）**

- 整个 `/api/user/access_tokens` 组：`GET /api/user/access_tokens`、`/catalog`、`/scopes`、
  `POST /api/user/access_tokens`、`PATCH /api/user/access_tokens/:id`、
  `DELETE /api/user/access_tokens/:id`、`DELETE /api/user/access_tokens/legacy`。
  即：**PAT 不能管理 PAT**，创建/改/删令牌只能用浏览器会话。
- 浏览器会话自身：`GET /api/user/sessions`、`DELETE /api/user/sessions/:sid`、
  `POST /api/user/sessions/revoke-others`。
- OAuth 相关：`POST /api/oauth/state`、`GET /api/oauth/:provider`、
  `POST /api/oauth/telegram/bind/start`。
- 支付合规：`POST /api/option/payment_compliance`；中继：`POST /pg/chat/completions`。

### 3. 高危二次验证（step-up）

危险动作在 scope 之上再要一次「安全教育凭证」（proof）：

1. `POST /api/verify`（`UserAuth` + 限流，`middleware/access_token_routes.go` 声明为 any）
   提交 `{"method": "...", "scope": "...", "context": {...}}`（`service.VerificationInput`），
   可用方法由 `GET /api/verify/methods` 列出（2fa / passkey / password / oauth / session）。
2. 服务端返回 `{"proof_token": "...", "expires_at": ..., "method": ..., "scope": ...}`。
3. 调用危险接口时带上请求头 `X-Security-Proof: <proof_token>`。

proof 的性质（`service/security_verification.go` + `service/auth_token.go`）：

- 有效期 60 秒（`SecurityProofTTL = time.Minute`）。
- **一次性消费**：`ConsumeOperationProof` 只接受一次，重复使用报
  `SECURITY_PROOF_CONSUMED`。
- **绑 scope + context**：scope 不匹配报 `SECURITY_PROOF_SCOPE_MISMATCH`，
  context 不匹配报 `SECURITY_PROOF_CONTEXT_MISMATCH`（例如渠道 key 的 context
  带 `channel_id`，管理员的 context 带被管理的用户）。
- 缺失头报 `SECURITY_PROOF_REQUIRED`，过期报 `SECURITY_PROOF_EXPIRED`，
  身份失效报 `SECURITY_PROOF_INVALID`。
- PAT 想拿 proof，本身还要有对应令牌 scope（`service/access_token_scope.go:219`
  `accessTokenVerificationScopes`）；该表里值为空的 scope（`access_token.generate`、
  `access_token.update`、`access_token.revoke`、`auth.login`）**PAT 永远拿不到**，
  报 `SECURITY_ACTION_FORBIDDEN`。

本仓库中至少这两个动作需要 proof：

| 动作 | 路由 | 需要的 verification scope | PAT 需要的令牌 scope |
|---|---|---|---|
| 查看完整渠道 key | `POST /api/channel/:id/key`（还需 RootAuth） | `channel.key.read` | `channel:secret_view` |
| 创建 / 修改 / 撤销 PAT | `POST /api/user/access_tokens`、`PATCH|DELETE .../:id` | `access_token.generate` / `access_token.update` / `access_token.revoke` | 无（PAT 被禁止） |

### 4. 中继接口 `/v1/*` 是另一套

`/v1/*`（chat/completions 等）用 `sk-` 开头的渠道令牌，与上面的 `Authorization: Bearer`
面板鉴权、PAT scope、proof 全部无关。本 CLI 不调用 `/v1/*`。

## 四、已知限制

- **登录令牌有效 15 分钟**：`service/auth_token.go:20` `AccessTokenTTL = 15 * time.Minute`，
  与实测一致。过期后 `whoami` 之类会返回 401，需要重新 `login`。
- **本版以只读为主**：13 条命令里只有 GET（外加 `login` 的 POST）。
  工作树上另有两个写子命令（`user-quota`、`channel-status`），语义是
  **默认 dry-run**：不给 `--yes` 只打印 `DRY-RUN <METHOD> <PATH>` 和格式化后的 body，
  不发请求；给 `--yes` 才发送并回显 `EXECUTED ... -> HTTP <code>`。
  这两个命令不在上表 13 条内，且 `channel-status` 的目标路由 `POST /api/channel/`
  在源码里是 `AddChannel`（`channel:sensitive_write`），而改单渠道状态的实际路由是
  `POST /api/channel/:id/status`（`channel:operate`）——该命令仍在评审，本文不为它背书。
- **需要 proof 的动作未实现**：查看完整渠道 key（`POST /api/channel/:id/key`）、
  PAT 管理（`/api/user/access_tokens` 全组）都不在本 CLI 中。`raw` 命令虽然能发
  POST，但不会自动走 `/api/verify` 换 proof，因此这两类动作经 `raw` 也做不成。
- **PAT 创建未端到端验证**：PAT 的 scope 强制、session-only、proof 绑定等规则来自
  源码与单元测试，本次没有在实例上完整跑通「浏览器会话建 PAT → 用 PAT 调接口」的闭环。
- **未验证**：老式（非 `nap_`）令牌的放行行为、`ACCESS_TOKEN_ROUTE_UNDECLARED` 的实际
  响应体、`channel:*` 五个 scope 在实例上的逐一表现，均未实测，只有源码依据。

## 五、三个真实示例

以下命令与输出取自 2026-11-27 的实测台账
`/root/account/archive/2026-11-27_newapi-cli/evidence/01-实测输出.txt`，原样引用，未做修饰。

### 示例 1：`whoami`（登录令牌已缓存）

```console
$ /root/.local/bin/newapi-cli whoami
用户      root (id=1, role=100)
显示名    Root User
分组      default
余额      199.992500 USD  (quota=99996250)
已用      0.845250 USD
请求数    9
```

对应 `GET /api/user/self`，走 `profile:read`。

### 示例 2：`channels --size 5`（渠道列表，含分页参数）

```console
$ /root/.local/bin/newapi-cli channels --size 5
id  name              type  status  group    models                                             used_quota  balance
1   local-token-yyrd  1     1       default  grok-4.7,deepseek-v4-flash,deepseek-v4.1-flash,g…  0.0075      0

(1 行)
```

对应 `GET /api/channel/?p=1&page_size=5`，走 `channel:read`。单元格超过 48 字符会被截断
（上表 `models` 列末尾的 `g…`）。

### 示例 3：`logs --size 3`（消费日志）

```console
$ /root/.local/bin/newapi-cli logs --size 3
id  username  type  group    model_name           channel_name      content     quota
60  root      2     default  deepseek-v4.1-flash  local-token-yyrd  -           0.0034
59  root      2     default  glm-5.3              local-token-yyrd  Model test  0.0022
58  root      2     default  grok-4.7             local-token-yyrd  Model test  0.0939

(3 行)
```

对应 `GET /api/log/?p=1&page_size=3`，走 `log:read`。`quota` 列按
1 USD = 500000 内部单位换算后显示。

### 补充：令牌无效时的样子（同台账）

```console
$ /root/.local/bin/newapi-cli --token nap_deadbeef whoami
查询失败: HTTP 401 AUTH_UNAUTHORIZED: Unauthorized, invalid access token
```

CLI 把服务端错误码原样带出来，便于区分「令牌无效（401）」与
「令牌有效但 scope 不够（403 `ACCESS_TOKEN_SCOPE_DENIED`）」。

## 附录 A：构建与源码位置

- 源码：`cmd/newapi-cli/main.go`（单文件，仅标准库）。
- 构建：`make newapi-cli`（产物 `bin/newapi-cli`），或
  `go build -o bin/newapi-cli ./cmd/newapi-cli`。
- 令牌缓存：`~/.newapi/token.json`，目录 0700、文件 0600，含 `base`、`token`、
  `access_expires_at`、`saved_at`。
- 契约来源：`middleware/access_token_routes.go`（路由→scope 表）、
  `service/access_token_scope.go`（目录与校验）、`service/security_verification.go`
  （proof）、`middleware/auth.go`（凭据分类与 403 码）。
