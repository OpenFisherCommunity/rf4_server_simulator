# 打包与部署规范文档（完整包落点、发布红线、AI 打包约束）

Status: in-progress

<!-- 验证：文档与本轮评审修正已完成；待真实出包一次验证自检清单后可改 done。 -->

## Problem Statement

「完整 Windows 包怎么打包、怎么部署、哪些文件不能碰」在仓库里没有唯一归属：

- `docs/deploy.md` 讲部署与端口，但混着源码构建、容器、客户端接入；
- `docs/release.md` 讲 CI 怎么拼包，面向维护者，不是给打包/部署的人看的；
- 玩家侧的 `快速开始.txt` 只在发布包里，仓库里看不到。

真实发生过的事故（运维视角）：

1. 开发者在自己的目录里跑过 `join.exe` 后再打包分发，收包人登录进了开发者的账号。
2. 升级时把旧版 `server_data/` 搬进新版，新版启动即失败。
3. 先启动新版再复制旧 `data/`，报 `database disk image is malformed`。

现有机制挡不住：这些都是「文件该放哪、什么不能转发」的口径问题，代码和 CI
都不检查，`docs/deploy.md` 又没有覆盖打包分发的职责边界（OFCL 侧 3 个工具、
`bin/join.json`、`certs/` 由谁生成）。

## Solution

新增一份面向「打包/部署的人或 AI」的权威文档 `docs/packaging-and-deploy.md`：

- 明确唯一合法打包链路（OFCL Release → rf4ss 流水线嵌入），列出两仓库职责边界；
- 给出完整包文件落点图，并把文件分三类：**发布必需生成物**、**运行时生成**、
  **本机凭据**；
- 7 条红线，每条附真实后果；
- 给 AI 的硬性约束（必须做 / 禁止做 / 三问判断法）；
- 出包前自检清单。

`CLAUDE.md` 事实入口表加一行指向它，`docs/README.md` 索引加一行登记。

## User Stories

1. 作为打包的人，我希望照文档核对包内文件，以便不会因为「顺手删掉 config.yaml
   和 certs/」发出一个起不来的包。
2. 作为部署的 AI，我希望知道哪些操作会让他人的数据或凭据离开本机，以便在动手前
   停下来问人。
3. 作为维护者，我希望红线的依据能追溯到一份 spec，以便有人想放宽时评审有据可依。
4. 边界：官方流水线产物可以整包转发；自己跑过、改过密钥或配置的目录一律不转发。

## Implementation Decisions

- 文档归属：完整包落点、发布红线、AI 打包约束 → `docs/packaging-and-deploy.md`；
  发布流水线实现与 secret → `docs/release.md`；部署、端口、源码构建 →
  `docs/deploy.md`；OFCL 客户端工具自己的打包规则 → OFCL 仓库 `docs/` 下的
  `packaging.md`。
  同一结论只写一处，其余给路径。
- 红线只写**能指到文件/脚本的禁令**，并区分「发布包必须有」与「转发时必须排除」。
  首版把两者混为一谈（要求包内没有 `config.yaml`、`certs/`），与
  `.github/scripts/build-release.sh` 实际行为冲突：该脚本从 `config.example.yaml`
  派生 `config.yaml`、用 openssl 生成 `certs/server.crt|key`，
  `tools/stage_ofcl_package.py` 再生成 `certs/join-config.key` 与 `bin/join.json`。
  已改为按「发布必需 / 运行时生成 / 本机凭据」分类列。
- `seed.exe` 禁令限定为「完整包 + `启动服务器.cmd`/`launcher.exe`」路径，
  不覆盖 `docs/deploy.md`「初始化数据」的源码手动流程（那里要求先跑
  `bin\seed.exe -config config.yaml`）。
- `join.exe` 凭据落点：以 OFCL 当前主线为准（`cmd/join/runtime_config.go` 的
  `runtimeCacheCandidates` 仍把 `exe/.rf4-join` 作为最后一档兜底），
  OFCL PR #31 的 `resolveSecretCacheDir` / `purgeExeLocalSecrets` 与 PR #32 的
  `tools/package-launcher.ps1` 清理**尚未合入**，文档按「未合入」写，
  不把它们当成既有防护。
- 玩家侧 `快速开始.txt` 生成模板（`.github/scripts/stage-windows-quickstart.sh`）
  同步同一口径：原「不要分享 config.yaml、certs\\」改为
  「发布包必须自带的别删 / 自己跑过改过的别再转发」，并把两仓库职责边界
  与「不要分享 data」拆成独立红线，避免用户在删掉必需文件与转发私钥之间二选一。
- 契约测试 `.github/scripts/test-stage-windows-quickstart.sh` 随文案更新断言；
  同时把 CRLF 断言从 `awk 'sub(/\r$/, "")'` 换成 `tr -cd '\r'` 计数——
  Windows 上的 gawk 以文本模式读文件时会吞掉 CR，`/\r$/` 永不命中，
  该断言在 Windows 本地恒为假红（Linux CI 不复现）。
- 不改代码、不改协议、不改表结构；本轮只动文档与发布文案/契约测试。

## Testing Decisions

- 测哪一层：文档层，用仓库既有的 `internal/doccheck`（`go run ./tools/doccheck`）。
  它负责本改动的四类可机械判定的失败：
  - `doc-index`：`docs/packaging-and-deploy.md` 必须在 `docs/README.md` 中登记；
  - `link`：文档内所有相对链接（含指向 `../specs/changes/.../spec.md`、
    `release.md`、`deploy.md`）必须存在；
  - `ref`：正文里出现的 `docs/*.md`、`specs/*.md` 路径必须存在；
  - `spec-status`：本 spec 的 `Status:` 必须是五态枚举之一。
- 期望值来源：`doccheck` 的规则与阈值由 `internal/doccheck` 的既有测试钉住，
  不依赖人工「看起来对」。回滚本改动（删文档、删索引行、删 spec）会让
  `doc-index` 或 `ref`/`link` 变红，不会静默通过。
- 人工复核项（doccheck 管不到，必须靠评审）：红线内容与
  `.github/scripts/build-release.sh`、`tools/stage_ofcl_package.py`、
  `docs/deploy.md` 的实际行为一致；自检清单里没有「要求删掉发布必需文件」的条目。
- 玩家文案契约：`bash .github/scripts/test-stage-windows-quickstart.sh` 断言
  stable/preview 两种通道下 `快速开始.txt` 都包含新红线口径、`启动服务器.cmd`
  全 CRLF。本地实测该脚本通过（`stage-windows-quickstart: stable/preview ok`）。
- 实机验证：本轮未做真实出包（未跑 `build-release.sh`，它需要 OFCL 包与
  `OFCL_RELEASE_TOKEN`）。自检清单待一次真实 Release/Preview 出包核对。

## Out of Scope

- 不重写 `docs/release.md`、`docs/deploy.md` 的既有内容，只在必要处加交叉链接。
- 不把 OFCL 侧的打包规则复制进本仓库（会漂移），只给路径与边界。
- 不改 `.github/scripts/*` 的流水线行为。
- 不新增自动化校验（如「自检清单项与脚本行为一致性」的测试）——需要解析 shell 脚本，
  超出本轮范围；先靠评审，若再出事故再建 spec。

## Further Notes

- 证据等级：
  - `[事实]` `build-release.sh` 生成 `config.yaml` 与 `certs/server.{crt,key}`：
    该脚本内有对应 `sed` / `openssl` 调用。
  - `[事实]` `certs/join-config.key` 与 `bin/join.json` 由
    `tools/stage_ofcl_package.py` 成对生成。
  - `[事实]` `build-release.sh` 出包前拒绝 `rf4server.db` / `*.db-wal` / `*.db-shm`。
  - `[事实]` OFCL 当前主线 `runtimeCacheCandidates` 仍含 `exe/.rf4-join` 候选；
    `resolveSecretCacheDir` 只存在于 OFCL PR #31（未合入）。
  - `[推断]` 事故 1（收包人登进打包者账号）的成因即凭据随 exe 目录分发；
    与 OFCL 侧 `secret_purge` 提交的诊断一致。
- 未验证：真实局域网多机部署与一次完整出包，仍是未验证项。
