package gameserver

import (
	"context"
	"encoding/json"
	"testing"
)

// 赠送技能改动必须一路走到玩家的有效加成：界面改的是 item_def 覆盖，游戏算的是
// effectiveFishingSkills 里的 GearNodes。中间任何一环没接上，玩家看到的技能等级就不会变。

// grantedNodesOf 读一根装备当前算出来的赠送节点等级。
func grantedNodesOf(t *testing.T, srv *Server, uid int64, guid string) map[int64]int64 {
	t.Helper()
	effects, err := srv.effectiveFishingSkills(context.Background(), uid, guid)
	if err != nil {
		t.Fatalf("算有效技能: %v", err)
	}
	out := map[int64]int64{}
	for k, v := range effects.GearNodes {
		out[k] = v
	}
	return out
}

func TestGearGrantedOverrideReachesEffectiveSkills(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	const uid = int64(1000001)

	// 真实存在的 Master 800：出厂赠送 502/506 各 3 级。
	var count int
	if err := db.SQL.QueryRow(`
		SELECT COUNT(*) FROM item_def WHERE item_id='tele_10169_800'`).Scan(&count); err != nil || count == 0 {
		t.Skip("静态目录里没有 tele_10169_800")
	}
	rod, err := srv.CreateItem(ctx, uid, "tele_10169_800", "backpack", 1)
	if err != nil {
		t.Fatalf("造竿: %v", err)
	}

	before := grantedNodesOf(t, srv, uid, rod.GUID)
	if before[502] != 3 || before[506] != 3 {
		t.Fatalf("出厂赠送应为 502=3、506=3，实得 %v", before)
	}

	// 覆盖：滑动钓组降到 1 级，另加一个有赠送先例的节点。
	patch, err := json.Marshal(map[string]any{"dmcgapifbdm": []any{
		map[string]any{"fopbhlmkcpe": float64(4), "iiijkdapekg": float64(506),
			"oalocpjcokm": float64(1), "liampcgfchp": float64(23), "jgjhipncckj": true},
		map[string]any{"fopbhlmkcpe": float64(4), "iiijkdapekg": float64(310),
			"oalocpjcokm": float64(2), "liampcgfchp": float64(20), "jgjhipncckj": true},
	}})
	if err != nil {
		t.Fatalf("构造补丁: %v", err)
	}
	if err := db.SetItemAttrOverride(ctx, "tele_10169_800", string(patch), "probe", "tester"); err != nil {
		t.Fatalf("写覆盖: %v", err)
	}

	// 同一入口重算：必须看到新的等级，且被移除的 502 不再赠送。
	after := grantedNodesOf(t, srv, uid, rod.GUID)
	if after[506] != 1 {
		t.Fatalf("滑动钓组等级 = %v，期望 1（覆盖没走到有效加成）", after[506])
	}
	if after[310] != 2 {
		t.Fatalf("新加的节点等级 = %v，期望 2", after[310])
	}
	if _, still := after[502]; still {
		t.Fatalf("已被移除的固定钓组仍在赠送：%v", after)
	}

	// 恢复默认后回到出厂值。
	if err := db.DeleteItemAttrOverride(ctx, "tele_10169_800"); err != nil {
		t.Fatalf("清除覆盖: %v", err)
	}
	back := grantedNodesOf(t, srv, uid, rod.GUID)
	if back[502] != 3 || back[506] != 3 {
		t.Fatalf("恢复后赠送 = %v，期望回到 502=3、506=3", back)
	}
}
