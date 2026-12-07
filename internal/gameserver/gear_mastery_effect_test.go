package gameserver

import (
	"context"
	"encoding/json"
	"math"
	"testing"

	"rf4server/internal/store"
)

// 送钓法熟练度落在 effectiveFishingEffects.GearMastery（按大类分账），而且百分比在
// item_def 里是按 f32 位模式存的。admin 侧写位模式、gameserver 侧解位模式，两边必须
// 是同一个数；这里刻意用位模式而不是十进制校验，免得两处一起算错还全绿。

func masteryOf(t *testing.T, srv *Server, uid int64, guid string) map[int64]float64 {
	t.Helper()
	effects, err := srv.effectiveFishingSkills(context.Background(), uid, guid)
	if err != nil {
		t.Fatalf("算有效加成: %v", err)
	}
	out := map[int64]float64{}
	for k, v := range effects.GearMastery {
		if v != 0 {
			out[k] = v
		}
	}
	return out
}

type masterySample struct {
	ItemID string
	Cat    int64
	Pct    float64
	Seq    int64
}

// firstMasteryRod 取一根确实送钓法熟练度的鱼竿，数值全部从静态目录读出来。
func firstMasteryRod(t *testing.T, db *store.DB) masterySample {
	t.Helper()
	rows, err := db.SQL.Query(`
		SELECT item_id, attrs_json FROM item_def
		WHERE category=3 AND json_extract(attrs_json,'$.dmcgapifbdm[0].fopbhlmkcpe') IS NOT NULL
		ORDER BY numeric_id`)
	if err != nil {
		t.Fatalf("查竿: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var itemID, raw string
		if err := rows.Scan(&itemID, &raw); err != nil {
			t.Fatalf("读竿: %v", err)
		}
		var attrs map[string]any
		if json.Unmarshal([]byte(raw), &attrs) != nil {
			continue
		}
		list, _ := attrs["dmcgapifbdm"].([]any)
		for _, raw := range list {
			m, _ := raw.(map[string]any)
			if kind, _ := m["fopbhlmkcpe"].(float64); kind != 3 {
				continue
			}
			cat, _ := m["pihmbmniond"].(float64)
			bits, _ := m["oalocpjcokm"].(float64)
			seq, _ := m["liampcgfchp"].(float64)
			pct := float64(math.Float32frombits(uint32(bits)))
			if cat > 0 && pct > 0 && seq > 0 {
				return masterySample{ItemID: itemID, Cat: int64(cat), Pct: pct, Seq: int64(seq)}
			}
		}
	}
	t.Skip("静态目录里找不到送钓法熟练度的鱼竿")
	return masterySample{}
}

// otherMasteryCat 取静态目录里另一个有赠送先例的大类，以及它实际送过的百分比。
func otherMasteryCat(t *testing.T, db *store.DB, exclude int64) (int64, float64, int64) {
	t.Helper()
	rows, err := db.SQL.Query(`SELECT attrs_json FROM item_def WHERE category=3 ORDER BY numeric_id`)
	if err != nil {
		t.Fatalf("查目录: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			continue
		}
		var attrs map[string]any
		if json.Unmarshal([]byte(raw), &attrs) != nil {
			continue
		}
		list, _ := attrs["dmcgapifbdm"].([]any)
		for _, r := range list {
			m, _ := r.(map[string]any)
			kind, _ := m["fopbhlmkcpe"].(float64)
			cat, _ := m["pihmbmniond"].(float64)
			if kind != 3 || int64(cat) == exclude {
				continue
			}
			bits, _ := m["oalocpjcokm"].(float64)
			seq, _ := m["liampcgfchp"].(float64)
			pct := float64(math.Float32frombits(uint32(bits)))
			if pct > 0 && seq > 0 {
				return int64(cat), pct, int64(seq)
			}
		}
	}
	t.Skip("静态目录里没有第二个送熟练度的大类")
	return 0, 0, 0
}

func TestGearMasteryOverrideReachesEffectiveSkills(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	const uid = int64(1000001)

	sample := firstMasteryRod(t, db)
	rod, err := srv.CreateItem(ctx, uid, sample.ItemID, "backpack", 1)
	if err != nil {
		t.Fatalf("造竿 %s: %v", sample.ItemID, err)
	}

	before := masteryOf(t, srv, uid, rod.GUID)
	if before[sample.Cat] != sample.Pct {
		t.Fatalf("夹具没建立：出厂应送大类 %d = %v，实得 %v", sample.Cat, sample.Pct, before)
	}

	otherCat, otherPct, otherSeq := otherMasteryCat(t, db, sample.Cat)
	patch, err := json.Marshal(map[string]any{"dmcgapifbdm": []any{
		map[string]any{
			"fopbhlmkcpe": float64(3), "pihmbmniond": float64(otherCat),
			"oalocpjcokm": float64(math.Float32bits(float32(otherPct))),
			"liampcgfchp": float64(otherSeq), "jgjhipncckj": true,
			"cahhdnicmbn": "00000000000000000000000000000000",
		},
	}})
	if err != nil {
		t.Fatalf("构造补丁: %v", err)
	}
	if err := db.SetItemAttrOverride(ctx, sample.ItemID, string(patch), "probe", "tester"); err != nil {
		t.Fatalf("写覆盖: %v", err)
	}

	// 换大类必须整套跟着换：新大类拿到百分比，旧大类立刻归零。
	after := masteryOf(t, srv, uid, rod.GUID)
	if after[otherCat] != otherPct {
		t.Fatalf("改后大类 %d 熟练度 = %v，期望 %v", otherCat, after[otherCat], otherPct)
	}
	if _, still := after[sample.Cat]; still {
		t.Fatalf("旧大类 %d 还在送：%v", sample.Cat, after)
	}

	if err := db.DeleteItemAttrOverride(ctx, sample.ItemID); err != nil {
		t.Fatalf("清除覆盖: %v", err)
	}
	back := masteryOf(t, srv, uid, rod.GUID)
	if back[sample.Cat] != sample.Pct {
		t.Fatalf("恢复后大类 %d = %v，期望 %v", sample.Cat, back[sample.Cat], sample.Pct)
	}
	if _, extra := back[otherCat]; extra {
		t.Fatalf("恢复后仍多送大类 %d：%v", otherCat, back)
	}
}
