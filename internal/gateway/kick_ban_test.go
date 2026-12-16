package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"rf4server/internal/config"
	"rf4server/internal/logging"
	"rf4server/internal/proto"
	"rf4server/internal/store"
	"rf4server/internal/tunnel"
)

func buildTestAuthPacket(token string, reconnect bool) []byte {
	flag := byte(0x00)
	if reconnect {
		flag = 0x01
	}
	pkt := append([]byte{proto.AuthMagic, flag}, binary.LittleEndian.AppendUint32(nil, uint32(len(token)))...)
	return append(pkt, token...)
}

func startKickTestEnv(t *testing.T) (*LoginServer, *RealtimeServer, *SQLiteStore, *store.DB, chan *tunnel.Conn, chan uint64) {
	t.Helper()
	dir := t.TempDir()
	db := openGatewayTestDB(t)

	const psk = "kick-ban-test-psk"
	tunLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tunLn.Close() })

	tunConnCh := make(chan *tunnel.Conn, 4)
	openSIDCh := make(chan uint64, 8)
	go func() {
		for {
			nc, err := tunLn.Accept()
			if err != nil {
				return
			}
			c, err := tunnel.HandshakeServer(nc, psk)
			if err != nil {
				_ = nc.Close()
				continue
			}
			t.Cleanup(func() { _ = c.Close() })
			tunConnCh <- c
			go func(conn *tunnel.Conn) {
				for {
					rt, sid, _, err := conn.ReadRecord()
					if err != nil {
						return
					}
					if rt == tunnel.TypeOpen {
						openSIDCh <- sid
					}
				}
			}(c)
		}
	}()

	cfg := config.Gateway{
		LoginAddr:             "127.0.0.1:0",
		LoginCompatAddr:       "127.0.0.1:0",
		RealtimeAddr:          "127.0.0.1:0",
		CertFile:              filepath.Join(dir, "cert.pem"),
		KeyFile:               filepath.Join(dir, "key.pem"),
		AdvertiseHost:         "127.0.0.1",
		AdvertisePort:         9341,
		Region:                "CN",
		ServerName:            "RF4_566",
		LoginDomain:           "api.rf4game.ru",
		MaxConns:              32,
		AckClientFrames:       true,
		TransportKeepaliveSec: 3600,
		TokenTTL:              1,
		UseridStart:           1000001,
		JoinConfigKeyFile:     filepath.Join(dir, "certs", "join-config.key"),
	}
	if err := EnsureCert(cfg.CertFile, cfg.KeyFile, cfg.LoginDomain); err != nil {
		t.Fatal(err)
	}
	log := logging.Discard()
	storage := NewSQLiteStore(db, log)
	loginSrv, err := NewLoginServer(cfg, storage, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loginSrv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = loginSrv.Shutdown(context.Background()) })

	tm := NewTunnelManager(tunLn.Addr().String(), psk, log, nil, nil)
	rtSrv := NewRealtimeServer(cfg, storage, log, tm, nil)
	tm.SetGateway(rtSrv)
	if err := rtSrv.Listen(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = rtSrv.Serve() }()
	t.Cleanup(func() {
		_ = rtSrv.Close()
		tm.Close()
	})

	return loginSrv, rtSrv, storage, db, tunConnCh, openSIDCh
}

// TestGatewayTerminalCloseSendsHermesCloseFrameAndDropsHandoff 验证主服下发 admin_kick / banned
// 隧道 CLOSE 时，网关必须向客户端写出 5 字节 Hermes CLOSE 帧（[01 00 00 00 02]）、正常半关闭并清理 handoff。
func TestGatewayTerminalCloseSendsHermesCloseFrameAndDropsHandoff(t *testing.T) {
	t.Parallel()
	args, err := proto.EncodeValue(proto.Args524(), nil)
	if err != nil {
		t.Fatal(err)
	}
	boot := proto.BuildRequestEnvelope(8, 0, 1, append(args, 1))
	notice := proto.BuildRequestEnvelope(9, 24, 27, []byte("private notice"))
	ban := tunnel.BanNoticePrefix + string(notice)
	for _, tc := range []struct {
		name, reason               string
		data                       []byte
		queued, resume, wantNotice bool
	}{
		{name: "admin_kick", reason: "admin_kick"},
		{name: "banned", reason: "banned"},
		{name: "boot_queued", reason: ban, data: boot, queued: true},
		{name: "non_boot_written", reason: ban, data: proto.BuildResponseEnvelope(8, args)},
		{name: "ban_notice", reason: ban, data: boot, wantNotice: true},
		{name: "ban_resumed", reason: ban, resume: true, wantNotice: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 各自使用独立端口与数据库，两次封禁提示仍各自等待完整阅读时间。
			t.Parallel()
			_, rtSrv, storage, db, tunConnCh, openSIDCh := startKickTestEnv(t)
			ctx := context.Background()
			const uid int64 = 1000001
			if _, err := db.EnsureProfile(ctx, uid); err != nil {
				t.Fatal(err)
			}
			token := NewToken(uid)
			if err := storage.SaveToken(ctx, token, TokenInfo{Userid: uid, IssuedAt: time.Now().Unix(), Region: "CN"}, time.Hour); err != nil {
				t.Fatal(err)
			}
			// 预置一条 handoff，确认强制踢出后会将其清理且不回写新快照。
			stream, err := proto.NewRC4([]byte(token))
			if err != nil {
				t.Fatal(err)
			}
			handoff := Handoff{Userid: uid, NextWireID: 7, RC4In: stream.Export()}
			if tc.resume {
				stream.Crypt(boot) // 重连沿用已经推进的下行流。
			}
			handoff.RC4Out = stream.Export()
			if err := storage.SaveHandoff(ctx, token, handoff, time.Hour); err != nil {
				t.Fatal(err)
			}

			conn, err := net.DialTimeout("tcp", rtSrv.RealAddr(), 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.Write(buildTestAuthPacket(token, tc.resume)); err != nil {
				t.Fatal(err)
			}
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			greet := make([]byte, 36)
			if _, err := io.ReadFull(conn, greet); err != nil {
				t.Fatalf("读问候失败: %v", err)
			}
			if string(greet) != proto.GreetingUUID {
				t.Fatalf("问候不符: %q", greet)
			}
			var releaseWriter func()
			if tc.queued {
				// OPEN 之后才登记写者。在此卡住登记，让隧道按顺序处理 DATA 和 CLOSE。
				rtSrv.writerMu.Lock()
				releaseWriter = sync.OnceFunc(rtSrv.writerMu.Unlock)
				defer releaseWriter()
			}
			if _, err := conn.Write(proto.BuildFrame(0, 1, []byte("<hermes></hermes>"))); err != nil {
				t.Fatal(err)
			}

			var tunConn *tunnel.Conn
			select {
			case tunConn = <-tunConnCh:
			case <-time.After(3 * time.Second):
				t.Fatal("隧道未连接")
			}

			var sid uint64
			select {
			case sid = <-openSIDCh:
			case <-time.After(3 * time.Second):
				t.Fatal("未收到主服 OPEN")
			}
			sess := rtSrv.byID(sid)
			if sess == nil || sess.resumed != tc.resume {
				t.Fatal("网关未按预期建立或恢复会话")
			}
			nextWireID := uint64(1)
			if tc.resume {
				nextWireID = handoff.NextWireID
			}
			if tc.data != nil {
				if err := tunConn.WriteRecord(tunnel.TypeData, sid, tc.data); err != nil {
					t.Fatal(err)
				}
				if !tc.queued {
					// 先从真实 TCP 连接读到完整下行帧，再让主服发 CLOSE。
					want := proto.BuildFrame(0, nextWireID, stream.Crypt(tc.data))
					first := make([]byte, len(want))
					if _, err := io.ReadFull(conn, first); err != nil || !bytes.Equal(first, want) {
						t.Fatalf("关闭前的下行帧不符: %v", err)
					}
					nextWireID++
				}
			}
			timeout := 3 * time.Second
			if tc.wantNotice {
				timeout = 12 * time.Second
			}
			start := time.Now()
			_ = conn.SetReadDeadline(start.Add(timeout))
			if err := tunConn.WriteRecord(tunnel.TypeClose, sid, []byte(tc.reason)); err != nil {
				t.Fatalf("写隧道 CLOSE 失败: %v", err)
			}
			if tc.queued {
				select {
				case <-sess.done:
				case <-time.After(2 * time.Second):
					t.Fatal("隧道未处理强制关闭")
				}
				if len(sess.outCh) != 1 || sess.framesSent.Load() != 0 {
					t.Fatal("引导包应仍在队列中且尚未写出")
				}
				releaseWriter()
			}

			got, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("未按时关闭连接: 已收到 %d 字节, err=%v", len(got), err)
			}
			if tc.wantNotice {
				frame, err := proto.ParseFrame(got)
				if err != nil || frame == nil || frame.FrameType != 0 || frame.WireID != nextWireID {
					t.Fatalf("封禁通知帧异常: %v %v", frame, err)
				}
				if !bytes.Equal(stream.Crypt(frame.Payload), notice) {
					t.Fatal("通知未正确送达")
				}
				if time.Since(start) < 7*time.Second {
					t.Fatal("未留出封禁提示的阅读时间")
				}
				got = got[len(frame.Raw):]
			}
			want := proto.BuildCloseFrame()
			if !bytes.Equal(got, want) {
				t.Fatalf("客户端未收到 5 字节 Hermes CLOSE 帧: got=%x want=%x", got, want)
			}

			// 确认 handoff 已被清理且未被写者重新保存。
			h, err := storage.LoadHandoff(ctx, token)
			if err != nil {
				t.Fatal(err)
			}
			if h != nil {
				t.Fatalf("强制踢出(%s)后不应保留 handoff: %+v", tc.name, h)
			}
		})
	}
}

// TestGatewayBannedLoginAndRealtimeRejection 验证封禁玩家在网关全部入口都被正确拦截：
// 1) HTTPS /login.php 返回 4.0.25034 封禁 XML（<logon success="false"><error>7</error><region>CN</region><block_reason>永久封禁&#xA;封禁理由：未提供</block_reason></logon>）；
// 2) 明文兼容口 /lv54/... 返回 <response success="false"><error>7</error><region>CN</region><block_reason>永久封禁&#xA;封禁理由：未提供</block_reason></response>；
// 3) 启动器 /api/join-login 返回 403，/api/join-session 返回 401；
// 4) SQLiteStore.LookupToken / SaveToken / SaveHandoff 拒绝封禁玩家；
// 5) realtime 重连握手（flag=0x01）收到 36 字节 RejectGreetingUUID 后断开。
func TestGatewayBannedLoginAndRealtimeRejection(t *testing.T) {
	loginSrv, rtSrv, storage, db, _, _ := startKickTestEnv(t)
	ctx := context.Background()
	const uid int64 = 1000001
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	acc, err := db.CreateAccount(ctx, store.AccountInput{
		Username:     "banned_angler",
		PasswordSHA1: "5baa61e4c9b93f3f0682250b6cf8331b7ee68fd8",
		CreatedBy:    "admin",
	}, uid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureProfile(ctx, acc.Userid); err != nil {
		t.Fatal(err)
	}

	// 封禁前先通过启动器登录拿一对有效令牌。
	form := url.Values{}
	form.Set("login", "banned_angler")
	form.Set("password", "5baa61e4c9b93f3f0682250b6cf8331b7ee68fd8")
	resp, err := joinTestClient().PostForm("https://"+loginSrv.Addr()+joinLoginEndpoint, form)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("封禁前启动器登录应 200，实得 %d", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 额外签发一对 uid=1000001 的旧凭据用于测试封禁拦截与重连拒绝。
	staleToken := NewToken(uid)
	if err := storage.SaveToken(ctx, staleToken, TokenInfo{Userid: uid, IssuedAt: time.Now().Unix(), Region: "CN"}, time.Hour); err != nil {
		t.Fatal(err)
	}
	staleLoginTok := NewLogintoken(uid)
	if err := storage.SaveToken(ctx, staleLoginTok, TokenInfo{Userid: uid, IssuedAt: time.Now().Unix(), Region: "CN"}, time.Hour); err != nil {
		t.Fatal(err)
	}

	// 仅改 profile.banned=1（模拟尚未删 gw_token 的瞬态）验证 LookupToken 兜底拒绝。
	if _, err := db.SQL.ExecContext(ctx, `UPDATE profile SET banned=1 WHERE uid IN (?,?)`, uid, acc.Userid); err != nil {
		t.Fatal(err)
	}

	if _, found, err := storage.LookupToken(ctx, staleToken); err != nil || found {
		t.Fatalf("封禁玩家的存量 token 不应通过校验: found=%v err=%v", found, err)
	}
	if err := storage.SaveToken(ctx, NewToken(uid), TokenInfo{Userid: uid, IssuedAt: time.Now().Unix(), Region: "CN"}, time.Hour); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("封禁玩家 SaveToken 应返回 sql.ErrNoRows，实得 %v", err)
	}
	if err := storage.SaveHandoff(ctx, staleToken, Handoff{Userid: uid, NextWireID: 9}, time.Hour); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("封禁玩家 SaveHandoff 应返回 sql.ErrNoRows，实得 %v", err)
	}

	// 1. HTTPS /login.php 返回 4.0.25034 封禁 XML（必须含 error=7 与 <region>）。
	httpsResp, err := joinTestClient().Get("https://" + loginSrv.Addr() + "/login.php")
	if err != nil {
		t.Fatal(err)
	}
	httpsBody, _ := io.ReadAll(httpsResp.Body)
	_ = httpsResp.Body.Close()
	if httpsResp.StatusCode != 200 || string(httpsBody) != `<logon success="false"><error>7</error><region>CN</region><block_reason>永久封禁&#xA;封禁理由：未提供</block_reason></logon>` {
		t.Fatalf("HTTPS 封禁登录响应不符: status=%d body=%s", httpsResp.StatusCode, httpsBody)
	}

	// 2. 明文兼容口 /lv54/... 返回 <response> 封禁 XML。
	plainResp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + loginSrv.CompatAddr() + "/lv54/https://api.rf4game.ru/login.php?login=return2")
	if err != nil {
		t.Fatal(err)
	}
	plainBody, _ := io.ReadAll(plainResp.Body)
	_ = plainResp.Body.Close()
	if plainResp.StatusCode != 200 || !strings.Contains(string(plainBody), `<response success="false"><error>7</error><region>CN</region><block_reason>永久封禁&#xA;封禁理由：未提供</block_reason></response>`) {
		t.Fatalf("明文兼容口封禁登录响应不符: status=%d body=%s", plainResp.StatusCode, plainBody)
	}

	// 3. 启动器 /api/join-login 返回 403，/api/join-session 返回 401。
	joinResp, err := joinTestClient().PostForm("https://"+loginSrv.Addr()+joinLoginEndpoint, form)
	if err != nil {
		t.Fatal(err)
	}
	_ = joinResp.Body.Close()
	if joinResp.StatusCode != http.StatusForbidden {
		t.Fatalf("封禁玩家 /api/join-login 应返回 403，实得 %d", joinResp.StatusCode)
	}
	sessForm := url.Values{}
	sessForm.Set("login", "banned_angler")
	sessForm.Set("token", staleToken)
	sessForm.Set("logintoken", staleLoginTok)
	sessResp, err := joinTestClient().PostForm("https://"+loginSrv.Addr()+joinSessionEndpoint, sessForm)
	if err != nil {
		t.Fatal(err)
	}
	_ = sessResp.Body.Close()
	if sessResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("封禁玩家 /api/join-session 应返回 401，实得 %d", sessResp.StatusCode)
	}

	// 4. realtime 重连握手（flag=0x01）应收到 36 字节 RejectGreetingUUID，让客户端立刻结束重试循环。
	conn, err := net.DialTimeout("tcp", rtSrv.RealAddr(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write(buildTestAuthPacket(staleToken, true)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	reply, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("读重连拒绝问候失败: %v", err)
	}
	if string(reply) != proto.RejectGreetingUUID {
		t.Fatalf("重连拒绝问候不符: got=%q want=%q", string(reply), proto.RejectGreetingUUID)
	}
}

func TestTimedBanLoginDetailsAndExpiry(t *testing.T) {
	login, _, storage, db, _, _ := startKickTestEnv(t)
	ctx := t.Context()
	const uid = 1000001
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	const password = "5baa61e4c9b93f3f0682250b6cf8331b7ee68fd8"
	acc, err := db.CreateAccount(ctx, store.AccountInput{Username: "timed_ban", PasswordSHA1: password, CreatedBy: "admin"}, uid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.EnsureProfile(ctx, acc.Userid); err != nil {
		t.Fatal(err)
	}
	reason := "聊天违规 & <警告>\n\n" + strings.Repeat("&", 580)
	want := "解封时间：2099-01-01 08:00:00 UTC+8\n封禁理由：" + reason
	if _, err = db.SQL.Exec(`UPDATE profile SET banned=1,ban_until=4070908800,ban_reason=? WHERE uid IN (?,?)`, reason, uid, acc.Userid); err != nil {
		t.Fatal(err)
	}
	for root, endpoint := range map[string]string{"logon": "https://" + login.Addr() + "/login.php", "response": "http://" + login.CompatAddr() + "/lv54/https://api.rf4game.ru/login.php?login=return2"} {
		resp, err := joinTestClient().Get(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		var reply struct {
			XMLName xml.Name
			Error   int    `xml:"error"`
			Reason  string `xml:"block_reason"`
			Region  string `xml:"region"`
		}
		err = xml.NewDecoder(resp.Body).Decode(&reply)
		resp.Body.Close()
		if err != nil || reply.XMLName.Local != root || reply.Error != 7 || reply.Region != "CN" || reply.Reason != want {
			t.Fatalf("login %s: %+v %v", root, reply, err)
		}
	}
	form := url.Values{"login": {"timed_ban"}, "password": {password}}
	endpoint := "https://" + login.Addr() + joinLoginEndpoint
	resp, err := joinTestClient().PostForm(endpoint, form)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 403 || body.Code != "account_banned" || body.Error != "账户已封禁\n"+want {
		t.Fatalf("join: %d %+v %v", resp.StatusCode, body, err)
	}
	if _, err = db.SQL.Exec(`UPDATE profile SET ban_until=unixepoch() WHERE uid IN (?,?)`, uid, acc.Userid); err != nil {
		t.Fatal(err)
	}
	resp, err = joinTestClient().PostForm(endpoint, form)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expired join status %d", resp.StatusCode)
	}
	if err = storage.SaveHandoff(ctx, "expired-ban", Handoff{Userid: uid, NextWireID: 9}, time.Hour); err != nil {
		t.Fatal(err)
	}
}

func TestBanFirstAutoLoginAfterRevocation(t *testing.T) {
	login, _, storage, db, _, _ := startKickTestEnv(t)
	ctx := t.Context()
	const uid = 1000001
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	token, short, legacy, expired := NewToken(uid), NewLogintoken(uid), NewLegacyLoginToken(), NewLegacyToken()
	for _, tok := range []string{token, short, legacy, expired} {
		ttl := time.Hour
		if tok == expired {
			ttl = -time.Minute
		}
		if err := storage.SaveToken(ctx, tok, TokenInfo{Userid: uid}, ttl); err != nil {
			t.Fatal(err)
		}
	}
	set := func(b store.Ban) {
		t.Helper()
		tx, err := db.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := db.SetBanTx(ctx, tx, uid, b); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	check := func(tok, want string) {
		t.Helper()
		for root, base := range map[string]string{"logon": "https://" + login.Addr(), "response": "http://" + login.CompatAddr() + "/lv54/https://api.rf4game.ru"} {
			resp, err := joinTestClient().Get(base + "/login_token.php?token=" + url.QueryEscape(tok))
			if err != nil {
				t.Fatal(err)
			}
			var reply struct {
				XMLName xml.Name
				Success bool   `xml:"success,attr"`
				Error   int    `xml:"error"`
				Reason  string `xml:"block_reason"`
				Token   string `xml:"token"`
			}
			err = xml.NewDecoder(resp.Body).Decode(&reply)
			resp.Body.Close()
			code := 0
			if want != "" {
				code = 7
			}
			if err != nil || reply.XMLName.Local != root || reply.Success || reply.Token != "" || reply.Error != code || reply.Reason != want {
				t.Fatalf("auto login %s: %+v %v", root, reply, err)
			}
		}
		if _, ok, err := storage.LookupToken(ctx, tok); ok || err != nil {
			t.Fatalf("revoked: %v %v", ok, err)
		}
	}
	reason := "第一段 & <详情>\n\n  " + strings.Repeat("长", 350)
	set(store.Ban{Active: true, Until: 4070908800, Reason: reason})
	for _, tok := range []string{short, token, legacy, token[:64]} {
		check(tok, "解封时间：2099-01-01 08:00:00 UTC+8\n封禁理由："+reason)
	}
	for _, tok := range []string{expired, NewToken(uid), token[:12], token + "x"} {
		check(tok, "")
	}
	set(store.Ban{Active: true, Reason: "修改后"})
	check(short, "永久封禁\n封禁理由：修改后")
	if _, err := db.SQL.Exec(`UPDATE profile SET ban_until=unixepoch() WHERE uid=?`, uid); err != nil {
		t.Fatal(err)
	}
	check(short, "")
	set(store.Ban{Active: true, Reason: "下一轮"})
	check(short, "")
	set(store.Ban{})
	if err := storage.SaveToken(ctx, legacy, TokenInfo{Userid: uid}, time.Hour); err != nil {
		t.Fatal(err)
	}
	set(store.Ban{Active: true})
	check(legacy, "永久封禁\n封禁理由：未提供")
	set(store.Ban{})
	check(legacy, "")
}
