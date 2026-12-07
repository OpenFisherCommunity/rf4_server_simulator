-- 装备型号属性覆盖。
--
-- 静态库 server_data/static.sqlite3 以只读方式 ATTACH，且被 SQLite authorizer
-- 挡住一切 DML，所以装备数值的调整一律落在这张主库表里，由 item_def 的 TEMP
-- 视图用 json_patch 合并生效（见 internal/store/staticdb.go 的 itemDefViewSQL）。
-- 视图是未限定 schema 查询的唯一入口，因此下发给客户端的属性、钓具物理结算、
-- 后台展示天然吃同一个数，不需要在每个读取点各加一次分支。
--
-- attrs_patch 只写要改的字段，键名沿用 item_def.attrs_json 的原始键；浮点量
-- 沿用配置的 IEEE-754 F32 位型写法（例如 1117791530 表示 80.07），换算的唯一
-- 入口是 admin 侧的 gearAttrCodec，不要手写位型。
CREATE TABLE IF NOT EXISTS item_attr_override(
    item_id     TEXT    NOT NULL PRIMARY KEY,
    attrs_patch TEXT    NOT NULL DEFAULT '{}',
    note        TEXT    NOT NULL DEFAULT '',
    updated_ts  REAL    NOT NULL DEFAULT 0,
    updated_by  TEXT    NOT NULL DEFAULT ''
);
