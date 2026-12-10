# 注册与玩家账号 —— 实现说明

> 本文只写**代码里已经存在的事实**。每条结论都标了文件与行号，改动前请先读对应源码；
> 与本文冲突时以代码为准，并回来修本文。
>
> 覆盖范围：玩家账号存储（`internal/store/repos_account.go`）、网关账号认证与
> 注册入口（`internal/gateway/login.go`、`internal/portal/portal.go`）、
> 后台账号管理 API（`internal/admin/accounts.go`）与后台页面
> （`internal/admin/web/app/pages/accounts.js`）。

---

## 0. 一句话说清它是什么

账号是**管理员发放制**，不是自助注册：

```
管理员 → 后台「玩家账号」页 → POST /api/accounts {username, password, note}
           │
           ├─ 用户名校验（3-20 位字母/数字/下划线）
           ├─ 密码校验（6-64 位）
           ├─ 单事务：分配 UID → 写 gw_account → 写回计数器
           ├─ 补建角色档案 profile（默认昵称 "player"）
           └─ 写 gw_account_log + audit_log 审计

玩家 → 拿管理员给的账号密码，直接登录游戏（HTTPS 登录口或一键加入 EXE）
```

与旧版（邀请码注册）相比，本次**去掉了邀请码**，也**关闭了玩家自助注册**：
`/api/register` 与 `/register` 默认直接返回 403。

**账号之间是隔离的**：玩家账号只能登录游戏与个人中心，**不能登录管理后台**
（后台走独立的 `admin_user` 表，见 §7）。

---

## 1. 代码位置总览

| 职责 | 文件 |
| --- | --- |
| 账号表结构与建号/改密/停用/删除 | [internal/store/repos_account.go](../internal/store/repos_account.go) |
| 账号归属登记（runtime 组） | [internal/store/repos_integrity.go](../internal/store/repos_integrity.go) |
| 表结构迁移 | [00102_gateway_account.sql](../internal/store/migrations/00102_gateway_account.sql) |
| 网关账号认证与注册入口拦截 | [internal/gateway/login.go](../internal/gateway/login.go) |
| 个人中心登录身份解析与注册处理 | [internal/portal/portal.go](../internal/portal/portal.go) |
| 后台账号管理 API | [internal/admin/accounts.go](../internal/admin/accounts.go) |
| 后台路由注册 | [internal/admin/api.go](../internal/admin/api.go) |
| 后台账号页面 | [internal/admin/web/app/pages/accounts.js](../internal/admin/web/app/pages/accounts.js) |
| 后台导航登记 | [internal/admin/web/app/main.js](../internal/admin/web/app/main.js) |
| 账号相关配置项 | [internal/config/config.go](../internal/config/config.go) |

---

## 2. 数据模型

### 2.1 `gw_account` —— 玩家登录账号

[00102_gateway_account.sql](../internal/store/migrations/00102_gateway_account.sql)：

```sql
CREATE TABLE IF NOT EXISTS gw_account(
    userid        INTEGER PRIMARY KEY,
    username      TEXT    NOT NULL COLLATE NOCASE UNIQUE,
    password_sha1 TEXT    NOT NULL,
    created_ts    REAL    NOT NULL DEFAULT 0,
    status        TEXT    NOT NULL DEFAULT 'active',
    note          TEXT    NOT NULL DEFAULT '',
    created_by    TEXT    NOT NULL DEFAULT '',
    updated_ts    REAL    NOT NULL DEFAULT 0
);
```

| 列 | 说明 |
| --- | --- |
| `userid` | 主键，**同时是 `profile.uid`**。账号不是独立身份，只是登录身份到角色 UID 的映射 |
| `username` | `COLLATE NOCASE UNIQUE` → 登录/建号**大小写不敏感**，`Angler` 与 `angler` 是同一个 |
| `password_sha1` | `SHA1(明文密码)` 的小写十六进制。**不是加盐哈希**，见 §6.1 |
| `status` | `active` / `disabled`。`disabled` 的账号无法登录游戏，即使密码正确 |
| `note` / `created_by` | 后台备注与建号管理员，便于追溯 |
| `updated_ts` | 最后一次改密/改状态的时间 |

### 2.2 `gw_account_log` —— 建号与改密审计

```sql
CREATE TABLE IF NOT EXISTS gw_account_log(
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    userid   INTEGER NOT NULL DEFAULT 0,
    username TEXT    NOT NULL DEFAULT '',
    action   TEXT    NOT NULL,
    actor    TEXT    NOT NULL DEFAULT '',
    detail   TEXT    NOT NULL DEFAULT '',
    ts       REAL    NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_gw_account_log_user ON gw_account_log(userid, ts);
```

`action` ∈ `create | update | password_reset | delete`，`actor` 是管理员用户名。

> 这套账号日志与后台 `audit_log` 是**两套**：前者记「这个账号经历了什么」，
> 后者记「哪个管理员做了什么」。删除账号后只有 `audit_log` 还留着操作痕迹。

### 2.3 表归属

[repos_integrity.go](../internal/store/repos_integrity.go) 把两张表登记为 **runtime 组**：

```go
// 玩家登录账号与管理员建号审计：属于运营配置与登录身份，不进玩家存档，
// 也不许 seed 覆盖（重跑 seed 清掉账号等于把玩家挡在门外）。
"gw_account", "gw_account_log",
```

含义：
- 不参与玩家存档的备份/导出；
- `seed` **不许覆盖**这两张表；
- 与 `gw_token` / `gw_handoff` 同组。

> 新增表**必须**在这里登记，否则 `ValidateTableOwnership` 会让相关测试直接失败
> （实测报「发现未登记归属的表」）。

---

## 3. 账号 UID 分配

### 3.1 为什么要偏移 1000

[repos_account.go](../internal/store/repos_account.go)：

```
// 旧逻辑按来源 IP 发的 UID 从 userid_start(+1) 起；账号 UID 从 +1000 起，
// 两段区间分开，避免已存在的局域网存档和注册账号撞号。
const AccountUIDOffset = 1000
```

| 身份来源 | UID 区间 | 说明 |
| --- | --- | --- |
| 设备身份（按来源 IP） | `userid_start`（本机固定）、`userid_start+1...` | 旧部署兼容，见 [login.go](../internal/gateway/login.go) 的 `useridForRemote` |
| 管理员创建的账号 | `userid_start + 1000` 起单调递增 | 账号固定 UID |

`config.yaml` 默认 `userid_start: 1000001` → 账号 UID 从 **1001001** 开始
（测试 `TestAdminCreatesPlayerAccount` 断言第一个账号就是 `1001001`）。

### 3.2 分配实现

`nextAccountUserid`（事务内）：

```go
next := useridStart + AccountUIDOffset
if useridStart <= 0 { next = 1 + AccountUIDOffset }
// kv.account_uid_seq 存已分配的最大值；下一个取 max(base, seq+1)
if err := tx.QueryRowContext(ctx, `SELECT v FROM kv WHERE k=?`, accountUIDSeqKey).Scan(&seq); err == nil {
    if n, convErr := strconv.ParseInt(seq, 10, 64); convErr == nil && n+1 > next { next = n + 1 }
}
```

- 计数器键：`kv.account_uid_seq`（`accountUIDSeqKey`）；
- **整个分配在创建事务内完成**，最后用 `INSERT ... ON CONFLICT DO UPDATE` 写回计数器；
- 并发安全依赖 SQLite 的写事务串行化，**不要**把「读计数器 → 分配 → 写回」拆成事务外的两步，
  否则两名玩家会拿到同一个 UID、共用一份档案与背包。

---

## 4. 后台创建账号（主入口）

### 4.1 API

| 方法 | 路径 | 认证 | 说明 |
| --- | --- | --- | --- |
| `GET` | `/api/accounts` | 必须登录 | 列表，每项附 `has_profile` |
| `POST` | `/api/accounts` | 必须登录 | **创建账号**（本次功能主入口） |
| `POST` | `/api/accounts/update` | 必须登录 | 改密 / 停用启用 / 改备注 |
| `POST` | `/api/accounts/delete` | 必须登录 | 删除登录身份（保留角色存档） |
| `GET` | `/api/accounts/logs?userid=` | 必须登录 | 账号生命周期日志 |

路由注册在 [admin/api.go](../internal/admin/api.go) 的 `NewServer`，全部包 `auth(...)`。

**列表项形状**（`accountView`，[accounts.go](../internal/admin/accounts.go)）：

```json
{
  "userid": 1001001, "username": "angler", "status": "active",
  "note": "首位玩家", "created_by": "admin",
  "created_ts": 1764..., "updated_ts": 1764...,
  "has_profile": true
}
```

> **响应里绝不出现 `password_sha1`**（有测试断言响应体不含 `password` 字样）。

### 4.2 校验顺序（`handleAccountCreate`）

顺序**不能调换**，它决定管理员看到哪条提示：

| # | 校验 | 失败码 | 提示 |
| --- | --- | --- | --- |
| 1 | JSON 解析 | 400 | `参数错误` |
| 2 | 用户名匹配 `^[A-Za-z0-9_]{3,20}$` | 400 | `用户名需为 3-20 位字母、数字或下划线` |
| 3 | 用户名 == 后台管理员名（大小写不敏感） | 409 | `该用户名已被后台占用，请换一个` |
| 4 | 密码长度 6–64 | 400 | `密码需为 6-64 个字符` |
| 5 | `ErrAccountExists` | 409 | `该用户名已被注册` |
| 6 | 其他写库错误 | 500 | `创建账号失败` |

要点：
- 第 3 步的「保留名」：后台管理员名不能被玩家账号占用，避免两套身份同名造成困惑；
- 用户名格式/密码长度**先于**写入校验，参数错不会被「用户名已注册」掩盖。

### 4.3 建号后的两件事

```go
// 补建角色档案：客户端首次连接依赖 profile 存在，且默认昵称必须是 "player"。
hasProfile := true
if _, err := s.db.EnsureProfile(r.Context(), account.Userid); err != nil {
    s.log.l.Error("玩家账号补建档案失败", "userid", account.Userid, "err", err)
    hasProfile = false
}
```

1. **补建角色档案**：`EnsureProfile` 用 `INSERT ... ON CONFLICT (uid) DO NOTHING`，
   默认昵称固定 `"player"`。
   - 源码注释明确要求：**不要生成 `player_<uid>`**，客户端首次连接依赖这个固定名称。
   - 补建失败**不回滚账号**（账号已提交），接口仍返回 200，但 `has_profile=false`，
     管理员可在列表里看到「缺失（进游戏后自动补建）」。
2. **写审计**：`gw_account_log(action='create')` + `audit_log(player_account_create)`。

---

## 5. 注册入口：默认关闭

### 5.1 路由与行为

| 路径 | 挂载点 | 默认行为 |
| --- | --- | --- |
| `POST /api/register` | 网关 `buildHandler` | **403 `注册接口未开放，请联系管理员创建账号`** |
| `POST /register` | 同上 | 同上 |
| `POST /portal/api/register` | `portal.Server.mux` | 同上 |

`isRegisterPath`（[login.go](../internal/gateway/login.go)）只认 `/api/register` 与 `/register`
两条精确路径；命中时交给 `portal.HandleRegister`，后者：

```go
if !s.opts.AllowPublicRegister {
    fail(w, 403, "注册接口未开放，请联系管理员创建账号")
    return
}
```

**关键不变量**：注册路径必须**明确拒绝**，不能落进登录流程
（否则 `{}` 会被当成登录请求，客户端会拿到一个假的 `<logon>`）。

### 5.2 开关

`gateway.player_register_enabled`（默认 `false`）控制是否允许玩家自助注册：

```yaml
gateway:
  player_register_enabled: false   # 默认：账号只能由管理员创建
```

设为 `true` 时走完整的自助注册实现（用户名/密码校验 + 建号 + 补建档案），
但**不需要邀请码**——邀请码机制已整体移除。

---

## 6. 密码与登录衔接

### 6.1 密码为什么是裸 SHA1

[repos_account.go](../internal/store/repos_account.go)：

```
// PasswordSHA1 是 SHA1(明文密码) 的十六进制小写串：4.0.25034 客户端
// 登录时只上报这个值，服务端拿不到明文，因此只能按同值比对。
```

两条路径的输入不同，**最终都归一到 SHA1**：

| 入口 | 服务端收到 | 处理 |
| --- | --- | --- |
| 后台建号（`/api/accounts`） | **明文** | `sha1Hex(req.Password)` 后落库 |
| 游戏登录（`/login.php`） | 客户端算好的 **SHA1** | 直接与库里的 `password_sha1` 常量时间比对 |
| 个人中心登录（`/portal/api/session`） | **明文** | `sha1Hex(password)` 后比对 |

> **这是产品约束，不是疏忽**：客户端只送 SHA1，服务端无法再加盐或换 bcrypt。
> 改算法必须同时改客户端，否则老客户端全部登录失败。
> 比对一律用 `subtle.ConstantTimeCompare`，不要用 `==`。

### 6.2 三处登录入口如何用账号表

| 入口 | 账号命中时 | 未命中时 |
| --- | --- | --- |
| `POST /login.php`（游戏） | 只认该账号的 `password_sha1`，绑定其固定 UID | 回退 `gateway.login_account/login_password` 单账号模式，UID 按来源 IP |
| `POST /portal/api/session`（个人中心） | 同上 | 用户名密码都留空 → 按来源 IP 设备身份 |
| `POST /api/join-login`（一键加入） | 同上 | 同上 |

### 6.3 停用账号的判定

`passwordCredentialsValid`（[login.go](../internal/gateway/login.go)）：

```go
if account, found := s.lookupAccount(ctx, login); found {
    // 被停用的账号一律拒绝，即使密码正确。
    if account.Status == store.AccountStatusDisabled {
        return false
    }
    return subtle.ConstantTimeCompare(
        []byte(strings.ToLower(password)), []byte(account.PasswordSHA1)) == 1
}
```

**关键规则**：账号命中后，配置账号的密码**不能**顶替该账号登录
（否则服主知道配置密码就能登进任何玩家账号）。

### 6.4 兼容「不带凭据」的旧部署

`handleLogin` 分三种情况：

```go
switch {
case strings.Contains(r.URL.Path, "login_token.php"):
    // 免密续登：只接受本网关签发过的 token
case s.hasCredentials(r):
    // 账号密码登录：命中 gw_account 绑定固定 UID；否则回退配置账号 → 按 IP
default:
    // 兼容旧部署：客户端不带凭据时沿用「按来源 IP 分配固定 UID」的设备身份模式
}
```

> 这条 `default` 分支是**必须保留的兼容行为**：上游既有测试与旧客户端
> （如 `/login.php` 直连）都不带凭据，删掉会让它们全部 401。

### 6.5 凭据可以放在 query，也可以放在 POST body

`handleLogin` 用 `r.ParseForm()` 一次性合并 URL query 与 form body，凭据读取统一走
`loginParam(r, key)`：**query 优先、body 兜底**，同一 key 上「去掉首尾空白后非空」
才算已指定。

凭据可以只在 body 里，因此不能只读 `r.URL.Query()`：那样 body 里的
`login`/`password` 会被忽略，`hasCredentials` 判为 false，登录落到 `default`
分支按来源 IP 分配 UID —— 现象是「后台建好了账号，别人联机却登不到那个账号上」，
而且不报错。要同时满足下面几条，缺一条就会重现该故障：

- **不能只认 query**；
- **不能把空串或纯空白 query 当作已指定**：有的封装会先拼 `?login=`，再把真实
  凭据放进 body；把空值算作「query 优先」会让凭据被丢弃、退回按 IP 分号。
- **不能扩到 token**：免密续登的 token 只从 URL query 读，属于既有客户端契约；
  改它等于扩大鉴权接受面，需要单独评估。

**不变量**：只要请求里出现过凭据字段（`login`/`password`，query 或 body 都算），
却取不出**可用**凭据（两者 TrimSpace 后都要有值），就一定会落到 `default` 按来源
地址分配 UID —— 这时必须记一条 warn，否则就是「登进去了，但不是我的号」且日志无痕。

覆盖的形态：

- `Content-Type` 不是 `application/x-www-form-urlencoded`（如 JSON）；
- 字段名不是 `login`/`password`（如 `user`/`pass`）；
- 字段名在、但值不全：只带 `login`、只带 `password`、两者皆空或只有空白；
  这条对 **query 与 body 一视同仁**（`?login=234` 这种没有 body 的同样告警）；
- body 超限、chunked 无法解析。

完全不带任何凭据字段的老请求（纯设备身份、按来源地址分配）保持静默——那是既有的
兼容路径，不是退化。

解析错误的**来源分开报**：URL query 的转义错误（如 `%zz`）记
「登录 URL query 解析失败」，body 侧错误（如 `request body too large`）记
「登录请求的参数解析失败」。两类错误排查方向不同，日志里能直接区分；
query 错误不论有没有 body 都会报，因为 `ParseForm` 会静默丢弃出错的那一对参数。

token 不在上述判断内：免密续登只接受 URL query 的 token，body 里的 token 不参与。

回归测试见 `internal/gateway/game_login_accounts_test.go`（body/query 两种传法、
错密码拒绝、query 优先、空 query 回退 body）与
`internal/gateway/login_body_parse_test.go`（空白 query、chunked、字段名不符、
凭据不完整（query 与 body 两路）、query 转义错误含带 body 与不带 body、
body 超限的来源区分、token 不接受 body、以及完整凭据/无凭据字段均不误报）。

---

## 7. 后台权限边界：玩家账号禁止登录后台

这是本次需求的核心约束，**由两套完全独立的账号表保证**，不是靠一个 `if` 判断。

### 7.1 两套身份对照

| | 玩家账号 | 后台管理员 |
| --- | --- | --- |
| 表 | `gw_account` | `admin_user` |
| 密码存储 | `SHA1(明文)` 十六进制 | `bcrypt` 哈希 |
| 登录入口 | `/login.php`、`/api/join-login`、`/portal/api/session` | `/api/login` |
| 令牌 | `gw_token` 里的 session token | JWT（HS256，12 小时） |
| 建号方式 | 管理员在后台「玩家账号」页创建 | `config.yaml` 的 `admin.username/password` 同步 |

### 7.2 为什么玩家账号登不进后台

后台登录 `handleLogin`（[admin/api.go](../internal/admin/api.go)）只调
`db.AdminVerify`，而 `AdminVerify`（[repos3.go](../internal/store/repos3.go)）:

```go
row := d.SQL.QueryRowContext(ctx, `SELECT id, password_hash FROM admin_user WHERE username=?`, username)
...
if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil { return false, nil }
```

它**只查 `admin_user`**，且用 bcrypt 比对。玩家账号：

1. 不在 `admin_user` 表里 → 查询直接无行 → `false`；
2. 即使同名（例如玩家叫 `admin`，但建号时已被 §4.2 第 3 步拦掉），
   密码存储格式也不同（SHA1 vs bcrypt），`CompareHashAndPassword` 必然失败。

测试 `TestPlayerAccountCannotLoginAdmin`（[accounts_test.go](../internal/admin/accounts_test.go)）
锁定这条边界：

```go
// 同名同密码登录后台必须失败。
code, _ = call("POST", "/api/login", "", `{"username":"angler","password":"secret123"}`)
if code != 401 { ... }
// 玩家账号不在 admin_user 表里。
```

### 7.3 反向也成立

`admin_user` 里的管理员**不是**游戏账号：它不在 `gw_account` 里，
所以管理员名不能直接用来登录游戏（除非同时建了同名的玩家账号，但那会被 §4.2 第 3 步拦住）。

---

## 8. 个人中心

### 8.1 两种身份

`loginIdentity`（[portal.go](../internal/portal/portal.go)）：

| 提交 | 身份 | 备注 |
| --- | --- | --- |
| 用户名+密码都留空 | **设备身份**（来源 IP → UID） | 单机旧行为；档案不存在时 404 提示「请先从当前设备进入游戏」 |
| 用户名 == 配置单账号名 | 设备身份 + 配置密码校验 | 让服主用配置账号也能进个人中心看该设备存档 |
| 其他用户名 | **账号身份**（`gw_account` 的固定 UID） | 档案不存在时 `EnsureProfile` 自动补建 |

### 8.2 会话

- `POST /portal/api/session` 成功返回 `{"token":"<32B 随机 hex>","userId":...}`；
- 会话存在 `portal.Server.sessions` 内存 map 里，**1 小时过期**，上限 **1024 条**（超了 503）；
- 校验时额外绑定来源 IP：`value.host != remoteHost(r)` → 401（换 IP 即失效）；
- `Authorization: Bearer <token>`；`DELETE /portal/api/session` 登出。

> 会话在内存里，**进程重启即全部失效**。这是有意的（单机/小规模部署，不引入额外表）。

### 8.3 保留名

`portal.Options` 的 `ReservedAccount` / `ReservedPassword` 就是
`config.yaml` 的 `gateway.login_account` / `gateway.login_password`：

- **建号时拒绝**用这个用户名（409）；
- 个人中心登录时命中这个用户名 → 走「设备身份 + 配置密码」分支。

---

## 9. 前端

### 9.1 后台「玩家账号」页

页面：[admin/web/app/pages/accounts.js](../internal/admin/web/app/pages/accounts.js)

- 状态徽章：
  ```js
  const STATUS_NAME = () => ({ active: '启用中', disabled: '已停用' });
  const STATUS_KIND = { active: 'ok', disabled: 'bad' };
  ```
- 顶部工具条：`创建账号` 按钮 + 搜索框 + 计数；
- 表格列：UID / 用户名（含备注）/ 状态 / 角色档案 / 创建时间 / 操作；
- 每行操作：`改密` / `停用↔启用` / `删除`（删除有二次确认弹窗）；
- 创建与改密弹窗用统一的 `formDialog`（内部包 `core.dialog` 的 `actions` 协议）；
- 未登录时渲染「这一页需要登录」占位，不显示数据；
- 侧栏有两张说明卡：「怎么给玩家开号」与「权限边界」。

导航登记：[main.js](../internal/admin/web/app/main.js) 的 `NAV` 与 `PAGES` 里加了 `accounts`。

### 9.2 i18n

页面的 51 个文案键分布在五种语言词表
（`locales/{zh,en,ru,ja,fr}.json`）里，新增键用脚本合并：

```powershell
python tools/add_accounts_i18n.py        # 合并「玩家账号」页文案
python tools/gen_admin_i18n.py           # 重新生成 locales.data.js（生成物，勿手改）
python tools/check_admin_i18n_keys.py    # 校验页面用到的键在五种语言里都存在
```

> `locales.data.js` 是**生成物**，注释明确写了「不要手改」。改词表后必须重跑
> `gen_admin_i18n.py`，否则浏览器里仍是旧文案。

---

## 10. 配置项

| 配置 | 位置 | 作用 |
| --- | --- | --- |
| `gateway.userid_start` | `config.yaml` | 账号 UID 基数；账号实际从 `+1000` 起 |
| `gateway.login_account` | `config.yaml` | 配置单账号名，**建号保留名**，不可被占用 |
| `gateway.login_password` | `config.yaml` | 配置单账号密码（明文，运行期算 SHA1 比对） |
| `gateway.player_register_enabled` | `config.yaml` | 是否允许玩家自助注册；**默认 false** |
| `gateway.portal_addr` | `config.yaml` | 个人中心独立 HTTP 监听（可选） |
| `admin.username` / `admin.password` | `config.yaml` | 后台管理员凭据（与玩家账号完全无关） |

---

## 11. 已知边界

- **没有找回密码**：玩家忘记密码需要管理员在后台「改密」。
- **没有邮箱验证**：账号只靠用户名+密码。
- **注册接口无限流**：因为默认关闭（403），秒过即走，不需要限流；
  若要打开 `player_register_enabled`，建议先在网关前置限流。
- **删除账号不删存档**：`DeleteAccount` 只删 `gw_account` 行。
  要连角色数据一起清，走后台的玩家删除接口（`/api/players/delete`）。
- **邀请码相关代码已移除**：`invite_code` / `invite_code_use` / `invite_code_log`
  三张表与后台邀请码页在本仓库**不存在**。若将来要恢复邀请制，
  需要新增迁移与 `RegisterAccountWithInvite` 这类事务，并重新评估 §5 的语义。

---

## 12. 测试、门禁与验证

### 12.1 现有测试

| 文件 | 覆盖 |
| --- | --- |
| [internal/store/repos_account_test.go](../internal/store/repos_account_test.go) | UID 互不相同且从 `+1000` 起、重名返回 `ErrAccountExists`、大小写不敏感、停用往返、非法状态拒绝、删除不删存档 |
| [internal/admin/accounts_test.go](../internal/admin/accounts_test.go) | 后台建号全流程、响应不含密码、补建档案、重名 409、非法参数 400、改密、停用、账号日志、**玩家账号无法登录后台**、删除保留存档 |
| [internal/gateway/join_login_test.go](../internal/gateway/join_login_test.go) | 后台建的账号能过 `/api/join-login`、错误密码 401、停用账号 401、配置信封可验签 |
| [internal/portal/portal_test.go](../internal/portal/portal_test.go) | 设备身份、会话绑 IP、购买幂等、资源可访问 |

### 12.2 关键断言（改代码别破坏它们）

```text
首个管理员建的账号        → userid == userid_start + 1000
重名建号（大小写不敏感）  → 409，且不产生第二行
不发密码字段              → 列表/创建响应体不含 password
玩家账号登录后台          → 401（且 admin_user 表里没有该用户名）
停用账号登录游戏/启动器   → 401
删除账号                  → gw_account 行消失，profile 仍在
新增表                    → 必须在 repos_integrity.go 登记，否则 store 测试失败
```

### 12.3 门禁

```powershell
go build ./...
go vet ./...
go test ./internal/store/ ./internal/admin/ ./internal/gateway/ ./internal/portal/ ./internal/config/
go test ./internal/joinconfig/...
go run ./tools/doccheck
```

### 12.4 本次实测结果（2026-12-06）

| 命令 | 结果 |
| --- | --- |
| `go build ./...` | 通过（exit 0） |
| `go test ./internal/store/` | 通过（含新增 6 个账号测试） |
| `go test ./internal/admin/` | 通过（含新增 3 个建号/越权测试） |
| `go test ./internal/gateway/` | 通过（含新增 4 个 join-login 测试） |
| `go test ./internal/portal/ ./internal/config/` | 通过 |
| `go test ./internal/joinconfig/` | 通过 |
| `go run ./tools/doccheck` | 通过（issues=0） |

---

## 13. 扩展指引

| 我要… | 改哪里 | 注意 |
| --- | --- | --- |
| 加「管理员重置玩家密码」的批量操作 | `admin/accounts.go` + 页面批量选择 | 每次改密都要写 `gw_account_log`，否则无法追溯 |
| 加账号登录审计（谁在哪登录） | `gw_account_log` 已有 `actor`；再补 `ip` 列 + 迁移 | 迁移必须 `IF NOT EXISTS` / 可重复执行；两表属 runtime 组 |
| 重新引入邀请制 | 新增 `invite_code` 迁移 + 条件 UPDATE 防并发超发 | 参考本仓库历史实现，但**要先改 §5 的 403 语义** |
| 改密码算法 | **不行**：客户端只送 SHA1（§6.1） | 必须同时改客户端，否则老客户端全挂 |
| 加多角色（一账号多 UID） | `gw_account` 加 `slot` 列 + 复合唯一键 | 会改变「账号=固定 UID」的核心不变量，需单独立项 |

---

## 14. 关键文件与行号索引

| 主题 | 位置 |
| --- | --- |
| 账号表结构 | [00102_gateway_account.sql](../internal/store/migrations/00102_gateway_account.sql) |
| 建号事务与 UID 分配 | [repos_account.go](../internal/store/repos_account.go) |
| 账号归属登记 | [repos_integrity.go](../internal/store/repos_integrity.go) |
| 账号认证（游戏登录） | [gateway/login.go](../internal/gateway/login.go) `passwordCredentialsValid` |
| 注册入口拦截 | [gateway/login.go](../internal/gateway/login.go) `isRegisterPath` / `serveSpecial` |
| 个人中心身份解析 | [portal/portal.go](../internal/portal/portal.go) `loginIdentity` |
| 后台账号 API | [admin/accounts.go](../internal/admin/accounts.go) |
| 后台路由注册 | [admin/api.go](../internal/admin/api.go) |
| 后台账号页面 | [admin/web/app/pages/accounts.js](../internal/admin/web/app/pages/accounts.js) |
| 后台导航 | [admin/web/app/main.js](../internal/admin/web/app/main.js) |
| 玩家账号测试 | [admin/accounts_test.go](../internal/admin/accounts_test.go)、[store/repos_account_test.go](../internal/store/repos_account_test.go) |
| 相关文档 | [管理控制台](admin-console.md) |
