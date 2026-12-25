# 渔轮本体耐久改为「本体 = 主齿轮寿命」

Status: in-progress

## Problem Statement

背包与信息面板里渔轮那一格耐久，玩家在官服实机看到的是**完全等于主齿轮（主动齿轮）的损耗**；本仓此前按"六件加权 + 最弱熔断件 + 0.15 容差"算出本体耐久，于是：
本体数值与官服对不上，修好主齿轮后本体也回不满（被其它件权重拖住），零件还新时本体又会被容差压顶。叠加 issue #1018（每尾固定再扣 0.0006 本体耐久）后，玩家侧看到的是"轮子掉耐久跟主动齿轮无关"，与官服手感背离。

## Solution

`reelBodyDurabilityInFields` 改为官服口径：

1. 任一熔断件（摩擦片 / 主齿轮 / 轴承 / 线杯 / 手柄）剩余寿命归零 → 本体为 0（零件坏了整轮坏，熔断语义保留）。
2. 否则本体 = 主齿轮（`reelPartCatGear`，客户端字段 `ibinolcnogf`）剩余寿命，不再做多件加权，不再有"最弱件 + 容差"压顶。
3. 轮油只反映油况：既不进本体，也不熔断（油干了是变差，不是坏）。
4. 缺件按满寿命处理（老档少件不误判损坏），与竿侧「本体 = 竿坯寿命」同一口径。

`reelBodyWeight*` 六个权重常量与 `reelBodyWeakSpotTolerance` 删除。

## User Stories

1. 作为玩家，我希望背包/信息面板里渔轮那格损耗跟官服一样，直接就是主动齿轮的损耗，这样我能按齿轮磨损判断该不该进修理工坊。
2. 边界：修好主齿轮后本体回满，其它件仍各自保留自己的磨损值。
3. 边界：摩擦片打滑只降制动力，没烧穿前不动本体；烧穿（寿命 0）时本体随熔断归零。
4. 边界：主齿轮磨到 0.3 时本体显示 0.3，不再被强行压到 0.45。

## Implementation Decisions

- 模块：`internal/gameserver/reel_part_wear.go`（`reelBodyDurabilityInFields`、熔断件清单；删除权重与容差常量）。
- 写库路径不变：`reel_fight_wear.go` 的 `applyFightReelWear`、`gear_damage.go` 的断件写回、`econ_market.go` 的工坊判损/报价仍读同一个本体值，因此三处自动跟随新口径。
- 数据与迁移：**不做老档回填**（玩家 2026-12-25 决定）。顶层写入仍只降不升，已有存档里高于主齿轮的旧值会在下次磨损/修理时自然收敛。
- 关联：issue #1018 的另一半（每尾固定扣 0.0006 改为 0，本体磨损只走轮内零件受力通道）同批落地。
- 依据：玩家官服实机观察（2026-12-25）+ `docs/analysis-reel-rod-wear-display-2026-12-14.md` §6 的历史回滚记录。

## Testing Decisions

- 改的测试（原来把"加权聚合"写死）：
  - `TestFightSettlementWearsPartsAndBody`：本体必须等于主齿轮寿命并同步落库；摩擦片只烧一半时本体不被拉低。
  - `TestReelOilDryIsNotABreakdown`：轮油干涸本体不变、也不判死。
  - `TestFusePartFailureZeroesBody`：齿轮 0.3 → 本体 0.3（不再 +0.15）；轴承归零 → 本体 0（熔断保留）。
  - `TestReelSlipDegradesFrictionWasherByStep`：单次打滑不动本体。
  - `TestWorkshopRepairOnlySelectedReelPart/gear`、`TestWorkshopWornReelDirectReplaceSequence`、`TestReelPartSnapshotWorkshop`：修好/换新主齿轮后本体回满。
- 回归：`go build ./...`、`go vet ./internal/gameserver`、`go test ./internal/gameserver`（全包通过）、doccheck。

## Out of Scope

- 不改零件磨损速率矩阵与「搏鱼受力秒」通道。
- 不改熔断件清单（电轮电机 81 仍不参与本体）。
- 不做老档顶层值回填/迁移。
- 不改工坊 21/1、21/2 的报价公式本身（只是随本体口径变化而变）。
