# 单机多账户 / 多存档切换（按登录名与自动登录 Token 识别存档）

Status: done

## Problem Statement

此前网关在 HTTP 登录入口（`login.php` / `steam.php`）仅按客户端来源 IP 分配 `userid`：本机固定返回 `gateway.userid_start`（默认 `1000001`），局域网其他 IP 写入 `gateway_ip_uids.json`。对于同一台电脑上启动客户端的玩家，无论在登录界面输入 `PlayerA` 还是 `PlayerB`，都会拿到同一个 `userid`，始终进入同一份角色存档，无法在单机环境下切换或保有多个本地角色。

## Solution

网关登录入口改为优先按客户端提供的 `login` 识别并持久化本地存档映射；当客户端走自动登录流程（未带 `login`、携带有效 `logintoken` / `token`）时，依据已登记在 `gw_token` 中的签发记录恢复对应的 `userid`；当两者都缺失或 token 已失效时，回退至原有本机固定与局域网按来源 IP 分配的兼容路径。游戏主服仍然完全按现有 `userid` 管理玩家档案与玩法数据，无需改动主服业务逻辑与游戏内协议。

## User Stories

1. 作为单机玩家，我希望在登录界面输入 `PlayerA` 进入存档 A、输入 `PlayerB` 进入存档 B、再次输入 `PlayerA` 回到存档 A，以便在一台电脑上体验多角色/多存档。
2. 作为游戏重启后的玩家，我希望客户端使用自动登录凭据重连时仍恢复上次登录的角色存档，而不是全部退回默认账号。
3. 作为升级前已游玩的本机老玩家，我希望升级后首次在本机输入用户名时能够承接原有的 `1000001` 存档，之前已保存的自动登录凭据也能直接恢复原存档。
4. 边界：未携带 `login` 与自动登录凭据的旧版请求或 `/steam.php` 请求照常走原来源 IP 回退；不同大小写或前后空白的同一登录名（如 `PlayerA` / `playera`）指向同一存档；伪造、未登记、短前缀或已过期的 token 不得恢复其他存档；存储不可用时登录返回 500 而非静默落入默认存档。

## Implementation Decisions

- 要改的模块：
  - `internal/store/migrations/00075_login_accounts.sql`：新增幂等表 `login_account(login_key PRIMARY KEY, login_raw, userid UNIQUE CHECK(userid > 0), created_ts, updated_ts)`。
  - `internal/store/repos_integrity.go`：将 `login_account` 登记进 `PlayerTables`，保证表归属校验与玩家存档备份口径一致。
  - `internal/gateway/store.go`、`internal/gateway/sqlitestore.go`：在 `Store` 接口与 `MemStore` / `SQLiteStore` 上新增 `LookupTokenExact`、`ResolveLoginUserid`（单连接 `BEGIN IMMEDIATE` 原子查重与发号）、`MaxAllocatedUserid`；`LookupToken` 保持精确优先 + 安全字面量前缀兜底语义不变。
  - `internal/gateway/login.go`：`handleLogin` 解析 URL query 与可选表单体中的 `login`（含合法性校验，控制字符/超长返回 400）及 `logintoken` / `token` / `login_token`；按「`login` 映射 → 已签发未过期自动登录 token 恢复 → 来源 IP 回退」三段解析 `userid`。首次在本机传入 `login` 时可认领未绑定的 `userid_start`（老局域网 IP 首次带 `login` 时认领 `gateway_ip_uids.json` 中自己对应的旧 UID），后续新号与 IP 回退均取 `max(userid_start, max(gateway_ip_uids), max(login_account), max(profile)) + 1`，避免撞号；单机默认登录不再生成 `gateway_ip_uids.json`。
- 要改的接口 / 命令 / 字段：不改动游戏客户端与主服之间的任何 TCP/protobuf 协议字段或 `<logon>` / `<response>` XML 结构（`tools/proto.ps1` 无协议契约变化）。
- 数据与迁移：新增 `00075_login_accounts.sql`（`CREATE TABLE IF NOT EXISTS`），不修改任何既有迁移；支持从 v74 等旧库无缝升级并在失败时完整回滚。
- 兼容：客户端版本基线 `4.0.25034` 及 7515 明文兼容口；`useridForRemote` 签名保持不变以兼容 `internal/portal`；回滚方式为回退上述迁移与 `internal/gateway` 登录映射逻辑（旧库中保留已建 `login_account` 表不影响旧逻辑读取）。

## Testing Decisions

- 测哪一层：
  - 存储迁移层（真实临时 SQLite）：`internal/store/migration_login_accounts_test.go` 验证空库幂等迁移、`ValidateTableOwnership`、唯一/非零约束、v74 旧库带存档升级以及触发器强制失败回滚后原档案不损。
  - 网关行为与集成层（真实 `SQLiteStore` + `testutil.StartGatewayWithStore` + `StubGameServer` + `FakeClient`）：`internal/gateway/login_account_test.go` 与 `internal/gateway/login_account_internal_test.go` 覆盖多账号切换与重启持久化、HTTPS 与 7515 自动登录 token 恢复与边界（伪造/短前缀/过期/显式 `login` 覆盖）、老本机/高 UID 存档继承不撞号、LAN IP 混合隔离、并发同名/异名发号、存储异常返回 500、端到端 realtime OPEN UID 校验。
- 期望值来自哪：按 `userid_start=1000001`、已知 SQLite 表状态、真实签发 XML 与桩主服记录的 `OPEN.Userid` 直接断言。
- 回滚后哪些测试会变红：
  - 回退 `00075_login_accounts.sql` 或 `PlayerTables` 登记 → `TestLoginAccountMigration*` 与 `TestTableOwnershipMatchesSchema` 变红。
  - 回退 `login.go` 的 `login` / 自动登录 token 解析 → `TestLoginMultiAccountSwitchAndPersistence`、`TestLoginAutoLoginRestoresSaveAcrossRestart`、`TestLoginEndToEndRealtimeDifferentSaves` 变红。

## Out of Scope

- 不实现注册系统、密码复杂度校验或密码验证（符合 Issue #563 范围）。
- 不修改 `internal/gameserver`、`internal/admin` 业务页面或 `/portal/` 鉴权逻辑。
- 未改变 `EnsureProfile` 的默认角色昵称 `"player"`。

## Further Notes

- `[事实]` `internal/gateway/login.go` 原实现通过 `s.useridForRemote(r.RemoteAddr)` 为本机固定返回 `1000001`，`internal/gateway/integration_test.go` 记录旧版客户端访问 `/lv54/https://api.rf4game.ru/login.php?login=return2&...` 时使用 `login` 查询参数。
- `[事实]` `internal/gameserver/server.go` 的 `openSession` 直接使用网关隧道 `OPEN` 传来的 `op.Userid`（按 `userid` 初始化和读写玩家存档）。
- `[事实]` 真实 RF4 `4.0.25034` 客户端登录界面实机联调已验证：客户端发送 `GET /login.php?login=PlayerA&password=&version=4.0.25034&...&region=CN&locale=zh-CN`，网关依次将 `PlayerA` 映射至 `1000001`、重复登录 `PlayerA` 复用 `1000001`、切换 `PlayerB` / `PlayerC` 分别分配 `1000002` / `1000003`，均成功建立 realtime 会话并在 `profile` 表生成独立角色存档。
- `[推断]` 真实 RF4 客户端自动登录时发送 `logintoken` / `token` 查询或表单参数（本实现同时兼容 `logintoken`、`token`、`login_token` 的 query 与 `application/x-www-form-urlencoded` 表单），并兼容 base64 中未转义 `+` 被解码为空格的场景；真实客户端各版本自动登录报文仍待实机验收。
- 未验证：真实 RF4 `4.0.25034` 及其他版本客户端重启后的自动登录实机联调（该路径目前通过自动化测试与真实网关进程 HTTP 烟测验证）。
