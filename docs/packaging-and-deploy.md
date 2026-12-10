# 打包与部署规范（打包/部署前必读）

> 这份文档给**打包/部署的人或 AI** 看。看完你应该知道：文件在哪、哪些是发布必需的、
> 哪些一碰就出事。每条红线后面写的后果都是真实发生过的。
>
> 本文只描述**现状**与**禁止项**；为什么这么定，见
> [specs/changes/packaging-and-deploy-doc/spec.md](../specs/changes/packaging-and-deploy-doc/spec.md)。

---

## 一、包是怎么来的（不要自己拼）

只有一条合法链路：

```text
OFCL 仓库 Release/Preview
        │  产出 OFCL-<version>-windows-amd64.zip
        │  （只含客户端工具；规范见 OFCL 仓库 docs/packaging.md）
        ↓
rf4ss 的 build-release.sh / build-preview.sh
        │  通过 OFCL_RELEASE_TOKEN 下载上面的包
        │  解压并把 bin/launcher.exe、bin/join.exe、bin/join-config-key.exe
        │  嵌进服务端 stage
        ↓
rf4_server_simulator-<version>-windows-amd64.zip   ← 用户下载这个
```

**禁止的反向操作**：不要从 rf4ss 里反向拼 OFCL 包，不要把 OFCL 源码复制进
rf4ss 仓库，不要手工把两个仓库的文件混在一个目录里发出去。

原因：两边各有自己的 `version.json`、构建脚本和发布工作流；手工拼接会造出一个
版本号、构建信息、信任配置都说不清楚的包，出问题时无法定位。

两个仓库的职责边界：

| 事项 | OFCL | rf4ss |
| --- | --- | --- |
| `launcher.exe` / `join.exe` / `join-config-key.exe` | 构建 | 只嵌入 |
| 服务端程序（`seed`/`gameserver`/`gateway`/`admin`） | 不构建 | 构建 |
| `bin/join.json` 与 `certs/join-config.key` 的生成 | 不生成 | 生成 |
| 数据库迁移的执行 | 只做备份/回滚 | 实现迁移 |
| `快速开始.txt` / `启动服务器.cmd` | 不生成 | 生成 |
| 完整 Windows 包 | 不产出 | 产出 |

---

## 二、完整包的文件落点（照这个核对，不要随意挪）

```text
rf4_server_simulator-<version>-windows-amd64/
├── 启动服务器.cmd              ← 服务端入口，启动 bin\launcher.exe
├── 加入服务器.cmd              ← 玩家入口，启动 bin\join.exe
├── 快速开始.txt                ← 面向用户的操作指引（含红线）
├── config.yaml                 ← 发布流水线由 config.example.yaml 派生（发布必需）
├── config.example.yaml         ← 配置模板
├── version.json                ← 发布通道与版本信息
├── ofcl-package.json           ← OFCL 包清单：版本、提交、入口
├── bin/
│   ├── seed.exe                ← 建库/迁移；launcher 自动调用（手动流程见红线 6）
│   ├── gameserver.exe          ← 游戏逻辑
│   ├── gateway.exe             ← 登录 + 实时连接（443 / 9341）
│   ├── admin.exe               ← 管理后台
│   ├── launcher.exe            ← OFCL：进程监督 + 控制中心(9500)
│   ├── join.exe                ← OFCL：登录并启动游戏
│   ├── join-config-key.exe     ← OFCL：从私钥导出配置公钥
│   └── join.json               ← 本机服务端可信配置（发布时生成，不要改）
├── certs/
│   ├── server.crt              ← HTTPS 证书（发布流水线生成，发布必需）
│   ├── server.key              ← HTTPS 私钥（发布流水线生成，发布必需）
│   └── join-config.key         ← 配置签名私钥 Ed25519（发布流水线生成，发布必需）
├── server_data/
│   ├── static.sqlite3          ← 只读静态资料，随版本更新
│   └── compat_parts.json
└── logs/                       ← 各组件日志，排查问题看这里
```

`data/` **不在发布包里**：它由 `seed`/各进程在首次启动后生成（`rf4server.db` 主库、
`-wal`/`-shm` 旁路文件、`data/backups/` 迁移前快照）。`build-release.sh` 出包前会检查
并拒绝任何 `rf4server.db` / `*.db-wal` / `*.db-shm`。

### 三类文件：发布必需 / 运行时生成 / 本机凭据

这是本文最容易看错的一节。`config.yaml` 和 `certs/` **不是**「不该出现在包里」的
东西——发布流水线必须生成它们，否则包起不来。

| 文件 | 谁生成 | 官方发布包里 | 转发「自己跑过/改过的目录」时 |
| --- | --- | --- | --- |
| `config.yaml` | `build-release.sh` / `build-preview.sh` 用 `config.example.yaml` 派生并替换 3 个占位密钥 | **必须有** | **禁止**（可能已换成你的密码、端口、PSK） |
| `certs/server.crt`、`certs/server.key` | 同上，openssl 自签名 | **必须有** | **禁止**（可能已被你重新生成） |
| `certs/join-config.key` | `tools/stage_ofcl_package.py` | **必须有** | **禁止** |
| `bin/join.json` | `tools/stage_ofcl_package.py`（由上面私钥推出公钥） | **必须有** | **禁止** |
| `data/` 及 `-wal`/`-shm`、`data/backups/` | `seed` 与各进程 | **不能有**（构建脚本会拒绝） | **禁止**（玩家存档与账号） |
| `bin/.rf4-join/` | `join.exe` 运行时缓存 | **不能有** | **禁止** |
| `%LOCALAPPDATA%\rf4-join\` | `join.exe` 登录凭据（`login.bin`、证书缓存） | 不在包内 | 与本机用户绑定，不随包 |

一句话：**官方流水线产物可以整包转发；你自己启动过、改过任何配置或密钥的目录，
只能自己留着。**

---

## 三、红线（一碰就出事）

### 红线 1：不要把跑过的整个目录打包分发

**后果**：收包人会用上你的登录凭证和服务器配置。

正确做法是分发官方 Release 产物，不要分发自己跑过的目录——**这是唯一可靠的防线**。

`join.exe` 的运行时缓存里包含登录态（`%LOCALAPPDATA%\rf4-join\login.bin` 等）。
当前 OFCL 主线（`cmd/join/runtime_config.go` 的 `runtimeCacheCandidates`）把
`exe/.rf4-join` 列为最后一档兜底候选，用户缓存目录不可写时凭据可能落到
`bin\.rf4-join\`，跟着包一起走。

OFCL 侧已有对应方案（`resolveSecretCacheDir` 从候选里剔除 exe 目录、
启动时 `purgeExeLocalSecrets` 清理残留、`tools/package-launcher.ps1` 打包前后清
`.rf4-join`），见 OFCL PR #31 / #32；**在它们合入并发布之前，不要把这层防护当成
既有事实**。

### 红线 2：不要转发改动过的 `config.yaml`、`certs/`、`data/`

**后果**：私钥泄漏 = 服务器被完全接管；存档泄漏 = 玩家数据外流。

明确两件事，别搞反：

- 官方发布包**自带** `config.yaml` 与 `certs/server.crt`、`server.key`、
  `join-config.key`。这些是发布必需生成物，**不要删**。
- 但你自己部署后改过密码/端口/PSK，或重新生成过证书，那份目录就**不要再转发**
  （哪怕对方是「一起玩的朋友」）。要给配置就发 `config.example.yaml` 让对方自己填。
- `data/` 永远不转发。

### 红线 3：不要把 `server_data/` 从旧版本搬到新版本

**后果**：新版读到缺表/缺列的旧静态资料，启动直接失败。

`server_data/static.sqlite3` 是**只读静态资料**，必须用新版自带的。
换版本只搬 `data/`。

### 红线 4：升级 `data/` 时必须「先复制、再启动」

**后果**：`database disk image is malformed`，服务起不来。

正确顺序（详见 OFCL 仓库的「跨版本升级与数据迁移」）：

```text
1. 完全退出旧版
2. 解压新版，先不要启动
3. 把旧版 data/ 复制进新版目录
4. 删掉新版 data/ 里残留的 rf4server.db-wal / -shm
5. 启动，等它自动迁移
```

原因：新版启动过一次就会留下 WAL 旁路文件；Windows 复制文件夹是合并语义，
不会清理它们，旧主库配新旁路文件就崩。

启动器会自动处理（清理旁路文件后重试一次 + 失败回滚），但**顺序仍然要守住**。

### 红线 5：不要改 `bin/join.json`

**后果**：客户端无法验证服务端配置签名，登录直接失败。

它由 `tools/stage_ofcl_package.py` 在打包时用本机 `certs/join-config.key`
推导出公钥生成，是**每台服务端唯一**的信任锚。

### 红线 6：走完整包 + launcher 流程时，不要手工跑 `seed.exe`

**后果**：与 launcher 的备份/回滚逻辑打架，可能留下不一致状态。

这条只约束**完整 Windows 包 + `启动服务器.cmd`/`launcher.exe`** 的路径：
`seed.exe` 由 launcher 在启动时自动调用（`prepareServer`），需要重新初始化就用
控制中心的重启。

**不覆盖**源码部署或手动启动流程：[部署指南](deploy.md) 的「初始化数据」要求在
启动 `gameserver`/`gateway` 前先运行一次 `bin\seed.exe -config config.yaml`
（重复运行安全），那里照旧执行，不受本条限制。

### 红线 7：不要同时跑多个 launcher / join

**后果**：端口占用、进程互相踩、反复重启。

统一从 `启动服务器.cmd` 一个入口进。

---

## 四、给 AI 的硬性约束

如果你是被要求「部署一下 / 打个包」的 AI，先读这节：

### 必须做

1. **先确认版本与通道**：stable 还是 preview，对应哪个 git tag。
2. **只从 GitHub Release 取产物**，不要用本地拼装目录。
3. 改配置前先备份 `config.yaml`。
4. 升级前先备份整个 `data/`（`launcher` 也会自动备份一份）。
5. 部署后验证：`http://127.0.0.1:9500/admin/` 可打开、三个组件都 running。
6. 报告里写明：版本号、commit、配置文件路径、data 备份位置。

### 禁止做

1. **禁止**把 `certs/`、`data/`、`config.yaml` 的**内容**打印到日志或对话里。
2. **禁止**删除官方发布包自带的 `config.yaml`、`certs/*`、`bin/join.json`
   ——缺任意一项，服务端起不来或玩家登录失败。
3. **禁止**在没有备份的情况下删除或覆盖 `data/`。
4. **禁止**手工拼接两个仓库的文件。
5. **禁止**为了「先跑通」跳过证书校验、配置签名校验或账号校验。
6. **禁止**修改 `bin/join.json`、`certs/join-config.key`。
7. **禁止**把 `server_data/` 从旧版本复制过来。
8. **禁止**删掉 `data/backups/`（那是回滚的唯一依靠）。
9. **禁止**在没有明确授权时把服务器暴露到公网（443/9341 会直接对外）。

### 判断「这算不算合规操作」

问三句：

- 这个操作会不会让**他人的**数据或凭据离开本机？
- 出事后能不能**回到操作前**（有没有备份）？
- 失败时的报错会不会把**密钥内容**暴露出来？

任一条是「会」，先停下来问人。

---

## 五、文档该写在哪

| 要说明什么 | 写在哪 | 不要写在哪 |
| --- | --- | --- |
| 用户怎么用、注意事项 | `快速开始.txt`（由 `.github/scripts/stage-windows-quickstart.sh` 生成） | README 里塞操作步骤 |
| 完整包文件落点、发布红线、AI 打包约束 | 本文件 | `快速开始.txt`（太长没人看） |
| 发布流水线的实现与 secret | [打包与 OFCL 嵌入](release.md) | 各处零散注释 |
| OFCL 客户端工具自己的打包规则 | OFCL 仓库 `docs/` 下的 `packaging.md` | 本文件（会漂移） |
| 升级顺序与故障修复 | OFCL 仓库的「跨版本升级与数据迁移」 | 各处零散注释 |
| 协议与玩法契约 | `specs/capabilities/` | 代码注释里 |
| 为什么这么决定 | `docs/adr/` 或 `specs/changes/<slug>/spec.md` | 提交信息里 |

---

## 六、自检清单（出包前逐条过）

```text
[ ] config.yaml 存在，且不是从某个已部署目录抄来的（由模板派生）
[ ] certs/ 下 server.crt、server.key、join-config.key 三件齐全
[ ] bin/join.json 有且只有一份，config_key 与 join-config.key 配对
[ ] 包内没有 data/、没有 bin/.rf4-join/
[ ] bin/ 下服务端程序（seed/gameserver/gateway/admin）齐全
[ ] 包内没有 OFCL 的 launcher.exe/join.exe/join-config-key.exe 之外多余的客户端工具
[ ] 快速开始.txt 存在且包含红线章节
[ ] server_data/static.sqlite3 是本版本自带的
[ ] version.json 的版本与 git tag / 通道一致
[ ] ofcl-package.json 的 git_commit 与 OFCL 侧一致
```

> 本文档随代码演进；改红线或流程要走 spec 并需维护者评审，不要由 AI 自行放宽。
> 本轮改动的依据与测试接缝见
> [specs/changes/packaging-and-deploy-doc/spec.md](../specs/changes/packaging-and-deploy-doc/spec.md)。
