# 渔轮/鱼竿磨损实时显示在组件页生效

Status: done

## Problem Statement

玩家搏鱼上鱼后，打开背包装备详情：钓组页能看到轮子/竿子损耗在涨，但组件页里各零件的损耗停在登录时的数值，要重新登录才刷新。只有炸轮、摩擦片烧穿这类情况组件页才跟着变。玩家无法在钓完鱼后直接查看本次磨损落在哪个零件上。

## Solution

磨损写入装备字段树时，同步推进被子件自己的配置版本戳；竿子受力磨损除了写零件耐久，还要把聚合出的本体耐久写回物品顶层耐久列。这样客户端在 4/22 物品更新里不会把磨损后的子件当成旧配置跳过，组件页无需重登即可显示最新损耗。

## User Stories

1. 作为玩家，我希望搏鱼上鱼后直接打开组件页就能看到本次各零件的损耗，以便判断该保养/更换哪个零件，不必重新登录。
2. 边界：装备缺子件的老存档不应被误判成损坏；已磨完的零件不再重复扣减；换件/修理仍能把耐久修回来。
3. 边界：炸轮、摩擦片烧穿引发的熔断表现保持原样（顶层归零、收不了线）。

## Implementation Decisions

- 模块：`internal/gameserver/reel_part_wear.go` 的 `wearPartsInFields` 与新增 `rodBodyDurabilityInFields`（竿本体聚合，供顶层耐久写回）、`reel_performance.go` 的 `degradeFrictionWasherFields`、`reel_fight_wear.go` 的 `applyRodStressWear`。
- 字段：子件的 `adhajflcpcd`（CS_CREATED，版本戳）——只在耐久实际变化时 bump，沿用 `bumpCreatedTicks(fields, wireClass)` 的单调推进口径。顶层 `item.durability` 由竿子聚合结果写回，只降不升。
- 协议：不改命令结构；4/22 继续走现有物品树下发，版本戳更新后客户端自然替换配置。
- 数据与迁移：不改表结构，不需要旧库升级。老存档里已存在的子件版本戳为 0，首次磨损后即推进并生效。
- 兼容：不改客户端；回滚方式是移除三处改动——`wearPartsInFields` 子件 bump、`degradeFrictionWasherFields` 摩擦片子件 bump、`applyRodStressWear` 竿顶层写回——对应的三个回滚校验测试会变红。
- 分析依据：`docs/analysis-reel-rod-wear-display-2026-12-14.md`。

## Testing Decisions

- 测哪一层：存储层（真实 SQLite）+ 单元（字段树纯逻辑）。用现有接缝 `wearReelFixture`、`newRigTestServer`，不新建框架。
- 期望值来源：
  - 主齿轮磨损后版本戳必须严格大于磨损前——来自客户端"版本更高才替换"的已验证行为，不是用实现代码复算。
  - 竿顶层耐久必须下降且等于零件聚合——来自玩家现象与 4/5 首帧顶层满、子件已磨的抓包对照。
- 回滚后变红的测试：
  - `TestPartWearBumpsChildVersionStamp`：移除 `wearPartsInFields` 的 bump 后报 `0 -> 0`。
  - `TestFrictionWasherWearBumpsChildVersionStamp`：移除 `degradeFrictionWasherFields` 的 bump 后报 `0 -> 0`。
  - `TestRodStressWearLowersTopDurability`：把 `UpdateItemFields` 改回传原值后报 `1.0 -> 1.0`。
- 完整回归：`TestFightSettlementWearsPartsAndBody`、`TestBurnedWasherBreaksReel`、`TestElectricReelMotorExcludedFromBodyAggregation`、`TestCatchWearBumpsItemVersionStamp`、`TestLeaderStressWearBumpsItemVersionStamp`、`TestReelPartWearMatchesOfficialRates`；vet、doccheck、build。全量 `go test ./...` 未跑（gameserver 包 800+ 测试默认 10 分钟超时，属既有问题）。
- 审计补测（2026-12-14）：摩擦片子件 bump 原缺专门断言，补 `TestFrictionWasherWearBumpsChildVersionStamp` 并做回滚校验。

## Out of Scope

- 不改顶层耐久的聚合口径（不改"加权综合 + 熔断"为"对齐主齿轮/竿坯"）。玩家曾要求后放弃，见分析文档 §6。
  - **已被取代（2026-12-25）**：玩家以官服实机确认"本体 = 主齿轮"，本口径改为齿轮基准，见 `specs/changes/reel-body-equals-gear/spec.md`。
- 不改组件的磨损速率与矩阵。
- 不改工坊 21/1、21/2 的报价与完好度字段。
- 不处理"顶层历史最低点高于当前子件加权"的存档不一致——写入只降不升，后续磨损自然收敛。

## Further Notes

- `[事实]` 磨损1抓包子件耐久持续增长但版本戳恒 0；磨损3抓包（修复后子件版本戳推进）；实测库 10 件装备的子件版本戳分布。
- `[事实]` 客户端反编译坐实 4/22 按子件粒度比较版本：`eegjkjenhoe::ppcleebjjpk`（IDA `0x1811444c0`）按 GUID 找现有配置、比较 `onobdmohahp+0x68`（adhajflcpcd），版本更高才替换；`imidndnknoo_iiigeliolfd`（`0x1811469d0`）对子对象数组逐项调用该函数。详见 `docs/analysis-reel-rod-wear-display-2026-12-14.md` §5。
- `[未验证]` 官服是否也推进子件版本戳；只有本地观察，没有官服对照包。
- 顶层耐久与子件之和的量级差（0.3% vs 0.0128%）不是本次问题：顶层记历史最低点、子件记当前值，合规。
