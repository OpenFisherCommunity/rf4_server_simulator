-- 渔轮轮根规格覆盖。
--
-- 轮根强度（客户端 csStrength / nlmnpekipjc）的来源是 internal/gameserver/assets/
-- reel_strength.json，按 ItemID 对齐"精确锁轮表"，不在 item_def.attrs_json 里，
-- 所以装备属性覆盖表管不到它。玩家改渔轮的锁轮公斤数时，界面那个数字就在这张表里。
--
-- 与 item_attr_override 分成两张表而不是混在一起：一张覆盖装备定义的 JSON 字段
-- （经 item_def 视图合并），一张覆盖这份人工整理的规格表；混在 attrs_patch 里会
-- 出现一个不存在于任何定义中的假键。
--
-- 只存轮根：基础制动力就是 attrs 里摩擦片对象的 omghfmdfjpc，已经走
-- item_attr_override 覆盖，不在这里开第二个入口。CHECK 是对外部工具直接改库的兜底。
CREATE TABLE IF NOT EXISTS reel_spec_override(
    item_id    TEXT NOT NULL PRIMARY KEY,
    root_spec  REAL NOT NULL CHECK(root_spec > 0),
    note       TEXT NOT NULL DEFAULT '',
    updated_ts REAL NOT NULL DEFAULT 0,
    updated_by TEXT NOT NULL DEFAULT ''
);
