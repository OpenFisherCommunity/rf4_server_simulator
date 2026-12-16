package store

import (
	"context"
	"testing"

	"rf4server/internal/ecology/paint"
)

func TestUpdateFishActiveBoostValueKeepsRarity(t *testing.T) {
	db := openStaticTestDB(t)
	ctx := context.Background()
	if err := db.SetFishActiveBoost(ctx, "boost-loc", "bream", 2, 2, "csv"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateFishActiveBoostValue(ctx, "boost-loc", "bream", 3.5, "test"); err != nil {
		t.Fatal(err)
	}
	var boost float64
	var rarity int64
	var source string
	if err := db.SQL.QueryRowContext(ctx,
		`SELECT boost,rarity_class,source FROM fish_active_boost WHERE loc='boost-loc' AND fish_key='bream'`,
	).Scan(&boost, &rarity, &source); err != nil {
		t.Fatal(err)
	}
	if boost != 3.5 || rarity != 2 || source != "test" {
		t.Fatalf("boost row = %v / rarity %d / source %s", boost, rarity, source)
	}
	// 缺失行按 rarity_class=4 落库（分档标签，不是倍率数值）。
	if err := db.UpdateFishActiveBoostValue(ctx, "boost-loc", "newfish", 1, "test"); err != nil {
		t.Fatal(err)
	}
	if b, ok := db.FishActiveBoostFor(ctx, "boost-loc", "newfish"); !ok || b != 1 {
		t.Fatalf("new boost = %v found=%v", b, ok)
	}
	if _, ok := db.FishActiveBoostFor(ctx, "boost-loc", "nofish"); ok {
		t.Fatal("missing boost should report not found")
	}
}

func TestTrimHotspotsToWaterUsesFixedPoints(t *testing.T) {
	db := openStaticTestDB(t)
	ctx := context.Background()
	// 自身热点：一个在水内格心 (12,4)，一个水外格心 (76,76)；同科临时点也有一外一内。
	gp := FishPaint{Loc: "trim-loc", FishKey: "globalfish", Mode: "global", Weight: 20, Color: "#fff",
		Enabled: true, ZoneEnabled: true,
		FixedPoints:  []paint.FixedPoint{{X: 12, Z: 4, Radius: 5}, {X: 76, Z: 76, Radius: 5}},
		SharedPoints: []paint.FixedPoint{{X: 20, Z: 4, Radius: 5, Source: "group_shared"}, {X: 84, Z: 4, Radius: 5, Source: "group_shared"}}}
	if err := db.SaveFishPaint(ctx, &gp, "test"); err != nil {
		t.Fatal(err)
	}
	// 区域鱼同样按固定点裁剪，不再有 mode=="area" 早退。
	area := FishPaint{Loc: "trim-loc", FishKey: "areafish", Mode: "area", Weight: 20, Color: "#fff",
		Enabled: true, ZoneEnabled: true, DepthBands: [][2]float64{{0, 30}},
		FixedPoints: []paint.FixedPoint{{X: 12, Z: 4, Radius: 5}, {X: 76, Z: 76, Radius: 5}}}
	if err := db.SaveFishPaint(ctx, &area, "test"); err != nil {
		t.Fatal(err)
	}
	water := []WaterCell{{GX: 1, GZ: 0, Kind: "river", Depth: 20}, {GX: 2, GZ: 0, Kind: "river", Depth: 20}}
	fishes, points, err := db.TrimGlobalHotspotsToWater(ctx, "trim-loc", water, "test")
	if err != nil {
		t.Fatal(err)
	}
	if fishes != 2 || points != 3 {
		t.Fatalf("trim result = fish %d points %d", fishes, points)
	}
	rows, err := db.ListFishPaint(ctx, "trim-loc")
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]FishPaint{}
	for _, p := range rows {
		byKey[p.FishKey] = p
	}
	if len(byKey["globalfish"].FixedPoints) != 1 || byKey["globalfish"].FixedPoints[0].X != 12 {
		t.Fatalf("global fixed points not trimmed: %+v", byKey["globalfish"].FixedPoints)
	}
	if len(byKey["globalfish"].SharedPoints) != 1 || byKey["globalfish"].SharedPoints[0].X != 20 {
		t.Fatalf("shared points not trimmed: %+v", byKey["globalfish"].SharedPoints)
	}
	if len(byKey["areafish"].FixedPoints) != 1 || byKey["areafish"].FixedPoints[0].X != 12 {
		t.Fatalf("area fixed points must be trimmed too: %+v", byKey["areafish"].FixedPoints)
	}
	// 水域为空 → 全图皆水域，不裁剪。
	if f, c, err := db.TrimGlobalHotspotsToWater(ctx, "trim-loc", nil, "test"); err != nil || f != 0 || c != 0 {
		t.Fatalf("empty water should skip trim: %d %d %v", f, c, err)
	}
}
