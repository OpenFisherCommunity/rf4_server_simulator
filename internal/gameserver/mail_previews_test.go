package gameserver

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"rf4server/internal/proto"
	"rf4server/internal/store"
)

func TestMailPreviewCatalog(t *testing.T) {
	t.Parallel()
	srv, db, _ := bundleTestEnv(t, 0)
	// 这些锚点同时锁定资源名写法；全目录循环由下面的静态库扫描覆盖。
	want := map[string]string{
		"feedadds_cookies":         "hvz_sup_009",
		"mix_cornflour":            "hvz_base_003",
		"box_feedadds_drykrill_10": "feedadds_drykrill",
		"box_mc_can_cola_10":       "mc_can_cola",
		"mc_can_cola":              "mc_can_cola",
		"rodblank_1609":            "components/preview_rodblank_l",
		"BLG_Spool_Bestia_1000":    "components/preview_coilshp_l",
		"card_a_catfish":           "card_a_catfish",
		"waders":                   "gift_bag_1",
	}
	var previews map[string]bool
	if path := os.Getenv("RF4_MAIL_PREVIEW_KEYS"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		if err := json.Unmarshal(data, &keys); err != nil {
			t.Fatal(err)
		}
		previews = make(map[string]bool, len(keys))
		for _, key := range keys {
			previews[key] = true
		}
	}
	rows, err := db.SQL.Query("SELECT item_id FROM item_def")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	known := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		known[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for id := range mailPreviewOverrides {
		if !known[id] {
			t.Errorf("邮件预览映射包含静态库中不存在的物品: %s", id)
		}
	}
	ctx := context.Background()
	for _, id := range ids {
		raw, err := json.Marshal([]store.MailItem{{ItemID: id, Qty: 2}})
		if err != nil {
			t.Fatal(err)
		}
		m := srv.buildMail11062(ctx, &store.MailRow{ID: 1, ItemsJSON: string(raw)})
		body, err := proto.EncodeValue(proto.Args524(m), srv.Table())
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		wire, n, err := proto.DecodeValue(body, 0, srv.Table())
		if err != nil || n != len(body) {
			t.Fatalf("%s decode: %v", id, err)
		}
		fields := wire.Items[0].Fields[1].Val.Items[0].Fields
		key := fields[3].StrOr()
		if fields[2].StrOr() != id || key == "" || fields[6].U32() != 2 || fields[1].U32() == 0 {
			t.Fatalf("%s 物品标识、数量或类别异常", id)
		}
		if expected, ok := want[id]; ok {
			if expected != key {
				t.Fatalf("%s: got %q want %q", id, key, expected)
			}
			delete(want, id)
		}
		if previews != nil && !previews[strings.ToLower(key)] {
			t.Fatalf("%s 找不到客户端预览 %q", id, key)
		}
	}
	if len(want) != 0 {
		t.Fatalf("缺少物品定义: %v", want)
	}
	t.Logf("已检查 %d 个物品的邮件附件", len(ids))
}
