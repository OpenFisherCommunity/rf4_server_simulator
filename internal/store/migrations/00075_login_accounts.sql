-- 单机多账户 / 多存档：登录名与玩家 UID 的持久映射。
-- login_key 为去首尾空白并转小写的规范化登录名，确保同一用户名大小写一致映射到同一存档；
-- userid 唯一且大于 0，防止不同登录名撞号共用同一份存档。
CREATE TABLE IF NOT EXISTS login_account(
    login_key  TEXT    PRIMARY KEY,
    login_raw  TEXT    NOT NULL,
    userid     INTEGER NOT NULL UNIQUE CHECK(userid > 0),
    created_ts REAL    NOT NULL DEFAULT 0,
    updated_ts REAL    NOT NULL DEFAULT 0
);
