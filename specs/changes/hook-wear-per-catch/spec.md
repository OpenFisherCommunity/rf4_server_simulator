# 多钩钓组按实际中鱼钩位计算鱼钩损耗

Status: done

## Problem Statement

玩家使用多钩派杆钓获多条鱼后，发现鱼钩耐久下降过快，需要频繁更换鱼钩。

## Solution

每条鱼结算只降低实际中鱼的鱼钩耐久，未参与搏鱼的钩位保持原耐久。

## User Stories

1. 作为玩家，多钩钓组中的未命中钩位不会因其他钩中鱼而磨损。
2. 旧存档中缺少中鱼钩 GUID 的待结算鱼仍按既有逻辑处理。

## Implementation Decisions

- 在结算耐久准备阶段使用 `RolledFish.HookGUID` 过滤多钩钓组的鱼钩磨损。
- 不改协议、数据表或客户端版本；旧档缺失钩 GUID 时保持既有磨损行为。

## Testing Decisions

- 用多钩钓组与 SQLite 存储接缝验证：仅实际中鱼的钩进入本尾鱼磨损变更。
- 期望耐久来自既定每尾鱼鱼钩磨损量，未选钩耐久保持不变。
- 已执行定向 gameserver 测试、`go vet ./internal/gameserver` 和 `go build ./internal/gameserver`。

## Out of Scope

不调整各类钓具每尾鱼磨损率，也不调整搏鱼受力磨损。

## Further Notes

- [事实] 鱼实例保存中鱼钩 GUID，多钩额外鱼单独经过同一结算函数。
- [事实] 结算磨损逐个处理钓组组件，原先没有按钩位过滤。
