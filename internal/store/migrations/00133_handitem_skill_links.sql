-- 弹弓、眼镜蛇各自跨浮子和水底共享等级，旧档由 SkillIdentity 按组取最高级。
INSERT INTO skill_link(node_id, link_id) VALUES
    (330, 4), (530, 4),
    (331, 5), (531, 5)
ON CONFLICT(node_id) DO UPDATE SET link_id = excluded.link_id;
