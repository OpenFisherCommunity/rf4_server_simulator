# 修复鲤鱼资格任务 3-2 无法完成

Status: done

## Problem Statement

鲤鱼资格任务 3-2（规则 7202）的文案是「仅使用人造玉米钓到一条至少 20 kg 的鱼」。
玩家只挂人造玉米钓到达标鱼后，任务进度不增加，任务无法完成。

旧实现按物品 ID 前缀 `zbs` 识别人造玉米，而实际人造玉米并不使用该前缀，
匹配不到饵就不会产生达标事件。

## Solution

改为按饵类识别「人造玉米」，并要求本次咬钩的天然饵挂载里只有人造玉米：

- 只挂人造玉米、单尾重量 ≥ 20 kg 时计 1 尾；
- 混挂其它饵类、只挂其它饵或重量不足时不计数；
- 同一挂载叠放多颗同味人造玉米仍按「只挂人造玉米」处理。

## User Stories

1. 作为玩家，我只挂人造玉米钓到 20 kg 以上的鱼时，任务 3-2 能正常计数并完成。
2. 边界：只挂其它饵、人造玉米与其它天然饵混挂、重量 19.999 kg 都不计数；
   传统 POP-up 单颗挂载两颗同味人造玉米（咬钩快照只有一个物品 GUID）仍计数。
3. 边界：搏鱼期间重启后，咬钩快照仍保留「是否混饵」，资格判定不退化。

## Implementation Decisions

- `internal/gameserver/qualification_rules.go`
  - 规则 7202 改为「饵类 = 10（人造玉米）+ 非混饵 + 重量 ≥ 20000 g」，
    删除按 `zbs` 前缀的占位匹配。
  - 资格事件新增 `MixedBait`；`qualificationEventForCatch` 从咬钩快照带入。
  - `qualificationMountedBait` 以第一颗天然饵的饵类为基准，后续天然饵类不同即
    标记混饵；拟饵（品类 17）分支保持原状。
- `internal/gameserver/fishing_persist.go`、`internal/store/repos_fishing_state.go`
  - 咬钩快照新增 `qual_bait_mixed`，随 `pending_json` / `armed_json` 一起序列化，
    重启恢复搏鱼中的鱼时判定不丢信息。
  - 不改表结构：快照是 JSON 列，新字段省略即 false，旧档直接兼容。
- 兼容：升级前已咬钩、快照里没有该字段的鱼按「未混饵」处理；该标记只用于 7202。

## Testing Decisions

- 行为层（真实 SQLite + 资格事件）：`TestQualification7202ArtificialCorn`
  - 只挂旧前缀 `zbs` 但饵类非 10：不计数；
  - 人造玉米 19.999 kg：不计数；
  - 人造玉米与其它天然饵混挂：不计数；
  - 传统 POP-up 单颗 62.836 kg 人造玉米：计数并完成；
  - 纯人造玉米 20 kg：计数并完成。
- 持久化：`TestFishingStateRestorePendingNoReroll` 的咬钩快照包含 `Mixed=true`，
  重启后按整结构比较，验证快照往返不丢字段。
- 回滚预期：删掉混饵判断后混挂用例变红；删掉饵类匹配后纯玉米用例变红。

## Out of Scope

- 不调整其它资格任务的饵类/重量条件；
- 不引入真实静态库数据（测试用合成 `item_def` 固定行为）；
- 不回溯升级前快照里已无法还原的混饵信息。

## Further Notes

- [事实] 任务文案见 `internal/gameserver/assets/qualification_texts_zh.json`
  （7202：only Artificial Corn，至少 20 kg）。
- [假设] 人造玉米的饵类 `fopbhlmkcpe = 10`：修复时按静态库核对，仓库内不含该
  静态库，测试用合成定义锁定行为。
- [已验证] 已在真实客户端实机钓鱼验证。
