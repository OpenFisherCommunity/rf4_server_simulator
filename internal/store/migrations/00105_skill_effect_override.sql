-- 技能效果覆盖。
--
-- 两个来源都需要覆盖，而它们各自都不能直接改：
--   skill_cast_effect_def 由 gameserver 每次启动按内置种子 UPSERT
--     （internal/gameserver/cast_skill_effects.go 的 ensureCastSkillEffects），改表活不过重启；
--   skill_def 是静态目录表，运行时只读挂载且被 SQLite authorizer 挡住写入。
--
-- 本表接在 skill_def 的 TEMP 视图上（见 internal/store/staticdb.go 的
-- skillDefViewSQL），与 item_def 同一套做法：profilebuild 的技能树下发、skills_ops 的
-- 学习判定、skill_identity 的身份表、learnedCastSkillPct 的加成汇总，四个读取点自动吃
-- 同一个值，不需要各自再判一遍有没有覆盖。
--
-- node_id 是技能节点号（708=用枪柄竿钓鱼、702=用纺车竿钓鱼），全局唯一。
-- 每一列留空（NULL）表示沿用官方值。
--
-- 现实约束：客户端 4.0.25034 的 15 个竿侧投距节点里 11 个 enabled=0，对应竿型的技能在
-- 游戏里根本点不到，等级恒为 0，此时改 per_level_pct 不会有任何效果——要先把 enabled 打开。
--
-- 本表是运维覆盖数据，不是玩家存档：列形状有变动时直接 DROP TABLE 再启动，这里会被
-- 重建（覆盖值可在后台重设）。不用 ALTER ADD COLUMN 补列，是因为建视图前必须先有列，
-- 而裸 ALTER 不可重复执行，会让下一次启动直接失败。
CREATE TABLE IF NOT EXISTS skill_effect_override(
    node_id       INTEGER NOT NULL PRIMARY KEY,
    per_level_pct REAL    CHECK(per_level_pct IS NULL OR (per_level_pct >= 0 AND per_level_pct <= 500)),
    max_level     INTEGER CHECK(max_level IS NULL OR (max_level >= 0 AND max_level <= 50)),
    unlock_pct    REAL    CHECK(unlock_pct IS NULL OR (unlock_pct >= 0 AND unlock_pct <= 100)),
    enabled       INTEGER CHECK(enabled IS NULL OR enabled IN (0, 1)),
    note          TEXT    NOT NULL DEFAULT '',
    updated_ts    REAL    NOT NULL DEFAULT 0,
    updated_by    TEXT    NOT NULL DEFAULT ''
);
