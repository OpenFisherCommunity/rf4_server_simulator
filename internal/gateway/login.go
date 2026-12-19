package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"rf4server/internal/config"
	"rf4server/internal/joinconfig"
	"rf4server/internal/metrics"
	"rf4server/internal/portal"
	"rf4server/internal/proto"
	"rf4server/internal/store"
)

// 指标（NewLoginServer 里注册；nil 时为 no-op 计数器）。
var (
	loginRequests prometheus.Counter
	loginIssued   prometheus.Counter
	loginErrors   prometheus.Counter
)

// GreetingUUID 客户端校验的服务端问候（协议常量，实现在 proto.GreetingUUID）。
const GreetingUUID = proto.GreetingUUID

const loginXMLTpl = `<logon success="true"><host>%s</host><port>%d</port>` +
	`<region>%s</region><server>%s</server><userid>%d</userid>` +
	`<token>%s</token><logintoken>%s</logintoken>` +
	`<logintokenexpires>%d</logintokenexpires></logon>`

// legacyLoginXMLTpl 是旧版 CN 客户端在 7515 明文兼容口上要求的响应格式。
// 客户端按 <response> 根节点解析；返回 <logon> 会报 Invalid URI。
const legacyLoginXMLTpl = `<?xml version="1.0" encoding="UTF-8"?>
<response success="true"><token>%s</token><host>%s</host><port>%d</port>` +
	`<region>%s</region><userid>%d</userid><logintoken>%s</logintoken>` +
	`<logintokenexpires>%d</logintokenexpires></response>`

// loginFailedXML 是凭据错时给 HTTPS 客户端的最小失败响应（客户端按 success 判断）。
const loginFailedXML = `<logon success="false"></logon>`

// legacyLoginFailedXML 是明文兼容口上的失败响应，根节点必须是 <response>。
const legacyLoginFailedXML = `<?xml version="1.0" encoding="UTF-8"?>
<response success="false"></response>`

// HTTPExtension 处理登录 HTTPS 端口上的 /ofcm/ 请求。
// 未匹配路由时不写响应并返回 false。扩展负责鉴权、限流和请求体上限。
type HTTPExtension interface {
	HandleHTTP(http.ResponseWriter, *http.Request) bool
}

// HTTPExtensionFunc adapts a route function to HTTPExtension.
type HTTPExtensionFunc func(http.ResponseWriter, *http.Request) bool

func (f HTTPExtensionFunc) HandleHTTP(w http.ResponseWriter, r *http.Request) bool {
	if f == nil {
		return false
	}
	return f(w, r)
}

// ChainHTTPExtensions composes independent extensions on the shared login TLS
// port. Each extension must return false without writing when its route does not
// match. The first extension that handles a request stops the chain.
func ChainHTTPExtensions(extensions ...HTTPExtension) HTTPExtension {
	filtered := make([]HTTPExtension, 0, len(extensions))
	for _, extension := range extensions {
		if extension != nil {
			filtered = append(filtered, extension)
		}
	}
	return HTTPExtensionFunc(func(w http.ResponseWriter, r *http.Request) bool {
		for _, extension := range filtered {
			if extension.HandleHTTP(w, r) {
				return true
			}
		}
		return false
	})
}

// LoginServer 在专用路由以外保留客户端任意路径登录。
type LoginServer struct {
	cfg       config.Gateway
	store     Store
	log       *slog.Logger
	handler   http.Handler
	srv       *http.Server
	ln        net.Listener
	compatSrv *http.Server
	compatLn  net.Listener
	ipUID     *ipUIDTable

	// 一键加入 / 注册相关状态
	joinLoginLimiter *joinLoginRateLimiter
	joinConfigKey    ed25519.PrivateKey // 配置签名私钥
	joinConfigCert   []byte             // 当前 TLS 叶证书 PEM（下发给启动器）
	httpExtension    HTTPExtension
	portalHandler    *portal.Server // 个人中心（含注册），仅账号库可用时非 nil
	portalSrv        *http.Server
	portalLn         net.Listener
}

const (
	// joinLoginEndpoint 启动器专用登录接口。
	joinLoginEndpoint = "/api/join-login"
	// joinSessionEndpoint 启动器校验缓存会话是否仍有效的接口。
	joinSessionEndpoint = "/api/join-session"
	// maxLoginBody 是登录类请求（/api/join-login、/api/join-session、/login.php）
	// 的表单体上限，统一 8 KiB。
	maxLoginBody = 8 << 10
)

// joinLoginResponse 是 /api/join-login 的成功响应：账号信息 + 拍平后的配置字段。
type joinLoginResponse struct {
	joinconfig.Config
	Userid     int64  `json:"userid"`
	Token      string `json:"token"`
	Logintoken string `json:"logintoken"`
	ExpiresAt  int64  `json:"expires_at"`
}

// joinLoginRateLimiter 按真实来源 IP 限流：5 次/分钟滑动固定窗口。
// X-Forwarded-For 不参与，防止伪造来源绕过限流。
type joinLoginRateLimiter struct {
	mu     sync.Mutex
	window map[string]*joinLoginWindow
}

type joinLoginWindow struct {
	start time.Time
	count int
}

const (
	joinLoginLimit      = 5
	joinLoginWindowSpan = time.Minute
)

func newJoinLoginRateLimiter() *joinLoginRateLimiter {
	return &joinLoginRateLimiter{window: map[string]*joinLoginWindow{}}
}

// allow 返回是否放行；不放行时 second 是建议的 Retry-After 秒数。
func (l *joinLoginRateLimiter) allow(remote string, now time.Time) (bool, int) {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	w, ok := l.window[host]
	if !ok || now.Sub(w.start) >= joinLoginWindowSpan {
		l.window[host] = &joinLoginWindow{start: now, count: 1}
		return true, 0
	}
	if w.count >= joinLoginLimit {
		retry := int(joinLoginWindowSpan.Seconds() - now.Sub(w.start).Seconds())
		if retry < 1 {
			retry = 1
		}
		return false, retry
	}
	w.count++
	return true, 0
}

// NewLoginServer 构建登录服务（含观测指标注册）。
func NewLoginServer(cfg config.Gateway, store Store, log *slog.Logger, obs *metrics.Server) (*LoginServer, error) {
	s := &LoginServer{
		cfg:              cfg,
		store:            store,
		log:              log,
		ipUID:            newIPUIDTable(cfg),
		joinLoginLimiter: newJoinLoginRateLimiter(),
	}
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("加载 TLS 证书: %w", err)
	}
	if len(cert.Certificate) > 0 {
		s.joinConfigCert = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	}
	// 配置签名私钥独立于 HTTPS 证书；轮换证书不需要重发客户端。
	if cfg.JoinConfigKeyFile != "" {
		s.joinConfigKey, err = joinconfig.EnsurePrivateKey(cfg.JoinConfigKeyFile)
		if err != nil {
			return nil, fmt.Errorf("加载一键加入配置签名密钥: %w", err)
		}
	}
	if storage, ok := s.store.(*SQLiteStore); ok {
		if err := s.ipUID.importLegacy(storage.DB, cfg.UseridStart); err != nil {
			return nil, err
		}
	}
	s.buildHandler()
	s.srv = &http.Server{
		Addr:              cfg.LoginAddr,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		},
	}
	if cfg.LoginCompatAddr != "" {
		s.compatSrv = &http.Server{
			Addr:              cfg.LoginCompatAddr,
			Handler:           s.handler,
			ReadHeaderTimeout: 10 * time.Second,
		}
	}
	if cfg.PortalAddr != "" && s.portalHandler != nil {
		s.portalSrv = &http.Server{
			Addr:              cfg.PortalAddr,
			Handler:           s.portalHTTPHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
	}
	// 指标（无观测端口时用本地一次性注册表，避免 nil 指标 panic）
	if obs != nil {
		reg := obs.Registry()
		loginRequests = metrics.NewCounter(reg, "gateway_login_requests_total", "登录请求数")
		loginIssued = metrics.NewCounter(reg, "gateway_tokens_issued_total", "签发 token 数")
		loginErrors = metrics.NewCounter(reg, "gateway_login_errors_total", "登录处理错误数")
	} else {
		reg := prometheus.NewRegistry()
		loginRequests = metrics.NewCounter(reg, "gateway_login_requests_total", "登录请求数")
		loginIssued = metrics.NewCounter(reg, "gateway_tokens_issued_total", "签发 token 数")
		loginErrors = metrics.NewCounter(reg, "gateway_login_errors_total", "登录处理错误数")
	}
	return s, nil
}

// SetHTTPExtension 在 Start 前注入可选扩展，与登录服务共用 TLS 证书和监听地址。
func (s *LoginServer) SetHTTPExtension(extension HTTPExtension) {
	s.httpExtension = extension
}

func (s *LoginServer) buildHandler() {
	s.handler = http.HandlerFunc(s.serveLogin)
	if storage, ok := s.store.(*SQLiteStore); ok {
		s.portalHandler = portal.NewWithOptions(storage.DB, s.useridForRemote, portal.Options{
			AllowPublicRegister: s.cfg.PlayerRegisterEnabled,
			UIDStart:            s.cfg.UseridStart,
			ReservedAccount:     s.cfg.LoginAccount,
			ReservedPassword:    s.cfg.LoginPassword,
		})
	}
}

// CN 客户端把 https:// 原样嵌进 /lv54/ 路径。不可用 ServeMux 清理双斜杠。
func (s *LoginServer) serveLogin(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/ofcm" || strings.HasPrefix(path, "/ofcm/") {
		// 扩展探测、未知路由和明文请求都不能回落到自动登录。
		if r.TLS == nil || s.httpExtension == nil || !s.httpExtension.HandleHTTP(w, r) {
			http.NotFound(w, r)
		}
		return
	}
	if s.portalHandler != nil {
		if strings.HasPrefix(path, "/portal/") {
			s.portalHandler.ServeHTTP(w, r)
			return
		}
		if isRegisterPath(path) {
			s.portalHandler.HandleRegister(w, r)
			return
		}
	}
	if !s.serveSpecial(w, r) {
		s.handleLogin(w, r)
	}
}

// portalHTTPHandler 只暴露个人中心与注册页，避免独立 HTTP 口误开登录/管理路由。
func (s *LoginServer) portalHTTPHandler() http.Handler {
	ph := s.portalHandler
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/portal/", http.StatusFound)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/portal/") && !isRegisterPath(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		ph.ServeHTTP(w, r)
	})
}

// isRegisterPath 对外开放的注册入口。客户端/第三方直接 POST JSON 到
// https://<登录域名>/api/register（兼容口同样可用）。
//
// 本次产品要求玩家不能自助注册：账号由管理员在后台创建。
// 因此该路径默认明确拒绝（403），而不是落进登录流程。
func isRegisterPath(path string) bool {
	return path == "/api/register" || path == "/register"
}

// clientPlainHTTP 判断请求是否来自旧版 CN 客户端的明文登录通道。
//
// 大陆云服务器上客户端无法直连 443，本机 TLS 代理会终止 TLS 后再用 HTTPS
// 打到网关，此时 r.TLS 恒非 nil。代理用 X-RF4-Client-Scheme 带上客户端的
// 原始协议；旧版 CN 客户端还会把上游 URL 原样编进 /lv54/... 路径。
// 不还原这一层，客户端会收到 <logon> 而不是它要求的 <response>，
// 表现为「发生内部服务器错误」并反复重试登录。
func clientPlainHTTP(r *http.Request) bool {
	if v := r.Header.Get("X-RF4-Client-Scheme"); v != "" {
		return strings.EqualFold(v, "http")
	}
	if strings.HasPrefix(r.URL.Path, "/lv54/") {
		return true
	}
	return r.TLS == nil
}

var presenceHTTPClient = &http.Client{Timeout: 3 * time.Second}

// serveSpecial 处理不属于登录流程的公共路径；命中并处理完返回 true。
//
//	POST /api/join-login：一键加入启动器专用登录。
//	GET  /.well-known/rf4-join.json：启动器运行时配置（签名信封）。
//	GET  /presence：代理到 gameserver 观测端口的在线玩家快照。
func (s *LoginServer) serveSpecial(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path == joinLoginEndpoint {
		s.handleJoinLogin(w, r)
		return true
	}
	if r.URL.Path == joinSessionEndpoint {
		s.handleJoinSession(w, r)
		return true
	}
	if r.URL.Path == joinconfig.EndpointPath {
		s.handleJoinConfig(w, r)
		return true
	}
	if r.URL.Path != "/presence" || r.Method != http.MethodGet {
		return false
	}
	upstream := strings.TrimSuffix(s.cfg.PresenceUpstream, "/")
	if upstream == "" {
		upstream = "http://127.0.0.1:9502"
	}
	target := upstream + "/presence"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return true
	}
	resp, err := presenceHTTPClient.Do(req)
	if err != nil {
		http.Error(w, "presence upstream unavailable", http.StatusBadGateway)
		return true
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 1<<20))
	return true
}

// handleJoinConfig 下发签名后的运行时配置信封。
func (s *LoginServer) handleJoinConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if len(s.joinConfigKey) == 0 || len(s.joinConfigCert) == 0 {
		http.Error(w, "join config unavailable", http.StatusServiceUnavailable)
		return
	}
	cfg, err := s.currentJoinConfigForRequest(r, time.Now())
	if err != nil {
		http.Error(w, "join config unavailable", http.StatusServiceUnavailable)
		return
	}
	data, err := joinconfig.Seal(cfg, s.joinConfigKey)
	if err != nil {
		http.Error(w, "join config signing failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

// joinLoginPort 推导一键加入配置里客户端应连接的登录端口。
//
// 只有 TLS 请求才有端口映射语义：容器内监听 8443、宿主机发布 443，此时 Host 端口
// 才是客户端可达端口；Host 未带端口按 HTTPS 默认 443。明文兼容口不是登录入口，
// 沿用监听端口，避免把 7515 下发成客户端登录端口。
func joinLoginPort(r *http.Request, listenPort int) int {
	if r == nil || r.TLS == nil {
		return listenPort
	}
	if port, ok := hostPortOf(r.Host); ok {
		return port
	}
	return 443
}

// hostPortOf 取 Host 头里的显式端口；没有端口或端口非法时返回 false。
func hostPortOf(host string) (int, bool) {
	_, portText, err := net.SplitHostPort(strings.TrimSpace(host))
	if err != nil {
		return 0, false
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return 0, false
	}
	return port, true
}

func isLoopbackHostString(host string) bool {
	h := strings.Trim(strings.TrimSpace(host), "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func remotePeerIP(remoteAddr string) net.IP {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr))
	if err != nil {
		host = strings.TrimSpace(remoteAddr)
	}
	return net.ParseIP(strings.Trim(host, "[]"))
}

// advertiseHostForRequest 根据来源请求自动适配返回给客户端的 realtime 地址：
// 固定发布地址或配置了非回环内网 IP 时直接使用该地址；否则当请求来自局域网其他机器时，
// 优先返回本次连接实际命中的本机内网网卡 IP，再退回自动检测到的首选 LAN IP，
// 本机回环请求仍返回 127.0.0.1（或配置的回环地址）。
func (s *LoginServer) advertiseHostForRequest(r *http.Request) string {
	configured := strings.Trim(strings.TrimSpace(s.cfg.AdvertiseHost), "[]")
	if configured != "" && !strings.EqualFold(configured, "auto") && (s.cfg.PinAdvertiseHost || !isLoopbackHostString(configured)) {
		return configured
	}
	if r != nil {
		peerIP := remotePeerIP(r.RemoteAddr)
		if peerIP != nil && config.IsLocalOrLANIP(peerIP) && !peerIP.IsLoopback() {
			if localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && localAddr != nil {
				if localIP := remotePeerIP(localAddr.String()); localIP != nil && config.IsLocalOrLANIP(localIP) && !localIP.IsLoopback() {
					return localIP.String()
				}
			}
			if reqHost := strings.TrimSpace(r.Host); reqHost != "" {
				hostOnly, _, err := net.SplitHostPort(reqHost)
				if err != nil {
					hostOnly = reqHost
				}
				if hostIP := net.ParseIP(strings.Trim(hostOnly, "[]")); hostIP != nil && config.IsLocalOrLANIP(hostIP) && !hostIP.IsLoopback() {
					return hostIP.String()
				}
			}
			if lanIP := config.PrimaryLANIP(); lanIP != "" {
				return lanIP
			}
		}
	}
	if configured == "" || strings.EqualFold(configured, "auto") {
		return "127.0.0.1"
	}
	return configured
}

func (s *LoginServer) currentJoinConfig(now time.Time) (joinconfig.Config, error) {
	return s.currentJoinConfigForRequest(nil, now)
}

func (s *LoginServer) currentJoinConfigForRequest(r *http.Request, now time.Time) (joinconfig.Config, error) {
	if len(s.joinConfigCert) == 0 {
		return joinconfig.Config{}, fmt.Errorf("当前 TLS 证书不可用")
	}
	listenAddr := s.cfg.LoginAddr
	if s.ln != nil {
		_, port, err := net.SplitHostPort(s.cfg.LoginAddr)
		if err == nil && port == "0" {
			listenAddr = s.ln.Addr().String()
		}
	}
	advHost := s.advertiseHostForRequest(r)
	host, port, err := joinconfig.LoginHostPort(listenAddr, advHost)
	if err != nil {
		return joinconfig.Config{}, err
	}
	// 端口映射部署（如容器把宿主机 443 发布到容器 8443）下监听端口不是客户端可达端口，
	// 一键加入配置必须下发客户端实际连到的那一个。
	port = joinLoginPort(r, port)
	return joinconfig.NewConfig(host, port, s.cfg.Region, s.cfg.ServerName, s.joinConfigCert, now)
}

func writeJoinLoginError(w http.ResponseWriter, status int, message string) {
	writeJoinRejection(w, status, map[string]string{"error": message})
}

func writeJoinBan(w http.ResponseWriter, ban store.Ban) {
	writeJoinRejection(w, http.StatusForbidden, map[string]string{
		"code": "account_banned", "error": "账户已封禁\n" + ban.Message(),
	})
}

func writeJoinRejection(w http.ResponseWriter, status int, body map[string]string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// handleJoinSession 校验启动器本地缓存的双令牌是否仍在网关有效且对应账号未停用。
func (s *LoginServer) handleJoinSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJoinLoginError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if r.TLS == nil {
		writeJoinLoginError(w, http.StatusBadRequest, "TLS required")
		return
	}
	if s.store == nil {
		writeJoinLoginError(w, http.StatusServiceUnavailable, "token store unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBody)
	if err := r.ParseForm(); err != nil {
		writeJoinLoginError(w, http.StatusBadRequest, "invalid session form")
		return
	}
	login := strings.TrimSpace(r.PostFormValue("login"))
	token := strings.TrimSpace(r.PostFormValue("token"))
	logintoken := strings.TrimSpace(r.PostFormValue("logintoken"))
	if login == "" || token == "" || logintoken == "" {
		writeJoinLoginError(w, http.StatusBadRequest, "missing session fields")
		return
	}
	tokInfo, ok, err := s.store.LookupToken(r.Context(), token)
	if err != nil {
		writeJoinLoginError(w, http.StatusInternalServerError, "token lookup failed")
		return
	}
	if !ok {
		writeJoinLoginError(w, http.StatusUnauthorized, "session revoked")
		return
	}
	loginTokInfo, loginOK, err := s.store.LookupToken(r.Context(), logintoken)
	if err != nil {
		writeJoinLoginError(w, http.StatusInternalServerError, "token lookup failed")
		return
	}
	if !loginOK || loginTokInfo.Userid != tokInfo.Userid {
		writeJoinLoginError(w, http.StatusUnauthorized, "session revoked")
		return
	}
	if acc, found := s.lookupAccount(r.Context(), login); found {
		if acc.Status == store.AccountStatusDisabled || acc.Userid != tokInfo.Userid {
			writeJoinLoginError(w, http.StatusUnauthorized, "session revoked")
			return
		}
	}
	pref, ok := s.joinGameLocale(w, r, tokInfo.Userid)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_ = json.NewEncoder(w).Encode(struct {
		OK bool `json:"ok"`
		gameLocale
	}{true, pref})
}

// handleJoinLogin 是启动器专用入口：认证成功后同时返回会话令牌和当前证书。
// 它不参与旧客户端的 login.php XML 协议，也不接受明文兼容口请求。
func (s *LoginServer) handleJoinLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJoinLoginError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if r.TLS == nil {
		writeJoinLoginError(w, http.StatusBadRequest, "TLS required")
		return
	}
	if allowed, retry := s.joinLoginLimiter.allow(r.RemoteAddr, time.Now()); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeJoinLoginError(w, http.StatusTooManyRequests, "too many login attempts")
		return
	}
	if s.store == nil {
		writeJoinLoginError(w, http.StatusServiceUnavailable, "token store unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBody)
	if err := r.ParseForm(); err != nil {
		writeJoinLoginError(w, http.StatusBadRequest, "invalid form data")
		return
	}
	login := strings.TrimSpace(r.PostForm.Get("login"))
	password := strings.TrimSpace(r.PostForm.Get("password"))
	var userid int64
	var ok bool
	if r.PostForm.Has("room_ticket") {
		if db, valid := s.store.(*SQLiteStore); valid && login != "" && !r.PostForm.Has("password") {
			userid, ok = db.DB.RedeemRoomInvite(r.Context(), login, r.PostForm.Get("room_ticket"), time.Now())
		}
		if !ok {
			writeJoinLoginError(w, http.StatusUnauthorized, "invalid or expired invitation")
			return
		}
	} else {
		if login == "" || password == "" {
			writeJoinLoginError(w, http.StatusUnauthorized, "invalid credentials")
			return
		}
		userid, ok = s.authenticateCredentials(r.Context(), r.RemoteAddr, login, password)
	}
	if !ok || userid <= 0 {
		loginErrors.Inc()
		s.log.Warn("启动器登录被拒绝", "remote", r.RemoteAddr, "login", login)
		writeJoinLoginError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	if banned, err := s.userBan(r.Context(), userid); err != nil {
		loginErrors.Inc()
		s.log.Error("启动器登录检查封禁状态失败", "err", err, "userid", userid)
		writeJoinLoginError(w, http.StatusInternalServerError, "ban status lookup failed")
		return
	} else if banned.Active {
		loginErrors.Inc()
		s.log.Info("封禁玩家拒绝启动器登录", "remote", r.RemoteAddr, "userid", userid)
		writeJoinBan(w, banned)
		return
	}
	cfg, err := s.currentJoinConfigForRequest(r, time.Now())
	if err != nil {
		writeJoinLoginError(w, http.StatusServiceUnavailable, "server certificate unavailable")
		return
	}
	pref, err := s.store.GameLocale(r.Context(), userid)
	if err != nil {
		s.log.Error("读取启动器语言偏好失败", "userid", userid, "err", err)
		writeJoinLoginError(w, http.StatusInternalServerError, "game locale unavailable")
		return
	}
	if pref.Region != "" {
		cfg.Region = pref.Region
	}
	token, logintoken, expires, err := s.issueJoinLoginTokens(r.Context(), userid, cfg.Region)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if banned, berr := s.userBan(r.Context(), userid); berr == nil && banned.Active {
				loginErrors.Inc()
				s.log.Info("封禁玩家拒绝启动器登录", "remote", r.RemoteAddr, "userid", userid)
				writeJoinBan(w, banned)
				return
			}
		}
		loginErrors.Inc()
		s.log.Error("启动器令牌签发失败", "err", err, "userid", userid)
		writeJoinLoginError(w, http.StatusInternalServerError, "token issue failed")
		return
	}
	loginRequests.Inc()
	loginIssued.Inc()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_ = json.NewEncoder(w).Encode(joinLoginResponse{
		Config:     cfg,
		Userid:     userid,
		Token:      token,
		Logintoken: logintoken,
		ExpiresAt:  expires,
	})
	s.log.Info("启动器登录成功", "remote", r.RemoteAddr, "userid", userid, "region", cfg.Region)
}

// issueJoinLoginTokens 同时签发 token 与 logintoken；第二枚写失败会回滚删除第一枚。
func (s *LoginServer) issueJoinLoginTokens(ctx context.Context, userid int64, region string) (string, string, int64, error) {
	now := time.Now()
	ttl := time.Duration(s.cfg.TokenTTL) * 24 * time.Hour
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	info := TokenInfo{Userid: userid, IssuedAt: now.Unix(), Region: region}
	token := NewToken(userid)
	if err := s.store.SaveToken(ctx, token, info, ttl); err != nil {
		return "", "", 0, err
	}
	logintoken := NewLogintoken(userid)
	if err := s.store.SaveToken(ctx, logintoken, info, ttl); err != nil {
		if rollbackErr := s.store.DeleteToken(context.WithoutCancel(ctx), token); rollbackErr != nil {
			if s.log != nil {
				s.log.Error("回滚启动器登录令牌失败", "err", rollbackErr, "userid", userid)
			}
			return "", "", 0, fmt.Errorf("%w（回滚会话令牌失败: %v）", err, rollbackErr)
		}
		return "", "", 0, err
	}
	return token, logintoken, now.Add(ttl).Unix(), nil
}

// JoinConfigKeyID 返回运行时配置签名公钥指纹，供启动日志核对。
func (s *LoginServer) JoinConfigKeyID() string {
	if len(s.joinConfigKey) == 0 {
		return ""
	}
	return joinconfig.KeyID(s.joinConfigKey.Public().(ed25519.PublicKey))
}

// Start 创建 TLS listener 并开始服务；返回错误 channel 与绑定错误。
func (s *LoginServer) Start() (<-chan error, error) {
	ln, err := net.Listen("tcp", s.cfg.LoginAddr)
	if err != nil {
		return nil, fmt.Errorf("登录服务监听 %s: %w", s.cfg.LoginAddr, err)
	}
	ln = config.WrapLocalOnlyListener(ln, s.log, "gateway.login")
	s.ln = tls.NewListener(ln, s.srv.TLSConfig)
	errCh := make(chan error, 3)
	go func() {
		if err := s.srv.Serve(s.ln); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("登录服务 %s: %w", s.cfg.LoginAddr, err)
		}
	}()
	if s.compatSrv != nil {
		compatLn, err := net.Listen("tcp", s.cfg.LoginCompatAddr)
		if err != nil {
			_ = s.ln.Close()
			return nil, fmt.Errorf("登录兼容口监听 %s: %w", s.cfg.LoginCompatAddr, err)
		}
		s.compatLn = config.WrapLocalOnlyListener(compatLn, s.log, "gateway.login_compat")
		go func() {
			if err := s.compatSrv.Serve(s.compatLn); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("登录兼容口 %s: %w", s.cfg.LoginCompatAddr, err)
			}
		}()
	}
	if s.portalSrv != nil {
		portalLn, err := net.Listen("tcp", s.cfg.PortalAddr)
		if err != nil {
			_ = s.ln.Close()
			return nil, fmt.Errorf("个人中心监听 %s: %w", s.cfg.PortalAddr, err)
		}
		s.portalLn = config.WrapLocalOnlyListener(portalLn, s.log, "gateway.portal")
		go func() {
			if err := s.portalSrv.Serve(s.portalLn); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("个人中心 %s: %w", s.cfg.PortalAddr, err)
			}
		}()
	}
	return errCh, nil
}

// Addr 实际监听地址（Start 之后有效）。
func (s *LoginServer) Addr() string {
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// CompatAddr 明文 HTTP 兼容口的实际监听地址；未启用时为空。
func (s *LoginServer) CompatAddr() string {
	if s.compatLn == nil {
		return ""
	}
	return s.compatLn.Addr().String()
}

// Shutdown 优雅停机。
func (s *LoginServer) Shutdown(ctx context.Context) error {
	var first error
	if s.compatSrv != nil {
		first = s.compatSrv.Shutdown(ctx)
	}
	if s.portalSrv != nil {
		if err := s.portalSrv.Shutdown(ctx); first == nil {
			first = err
		}
	}
	if err := s.srv.Shutdown(ctx); first == nil {
		first = err
	}
	return first
}

// PortalAddr 个人中心 HTTP 口的实际监听地址；未启用时为空。
func (s *LoginServer) PortalAddr() string {
	if s.portalLn == nil {
		return ""
	}
	return s.portalLn.Addr().String()
}

func (s *LoginServer) handleLogin(w http.ResponseWriter, r *http.Request) {
	loginRequests.Inc()
	// 客户端可能把 login/password 放在 URL query，也可能放在 POST form body。
	// ParseForm 一次读出 body 并合并 query；解析前限制体积，避免畸形请求无上限占用内存。
	s.parseLoginForm(w, r)
	_ = r.Body.Close()

	var userid int64
	var previousRegion string
	switch {
	case strings.Contains(r.URL.Path, "login_token.php"):
		// 免密续登：只接受本网关签发过的 token。
		info, ok := s.tokenLoginInfo(r)
		if !ok {
			// 封禁会在事务中删除登录凭据。只按原签发项的摘要选择拒绝文案，
			// 绝不将提示中的 userid 带入下方的登录成功或续签路径。
			token := strings.TrimSpace(r.URL.Query().Get("token"))
			if storage, ok := s.store.(*SQLiteStore); ok && token != "" {
				uid, ban, err := storage.DB.BanLoginNotice(r.Context(), token)
				if err == nil && ban.Active {
					s.writeBannedLogin(w, r, uid, ban)
					return
				}
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					s.log.Warn("读取自动登录封禁提示失败", "err", err)
				}
			}
			s.rejectLogin(w, r, "invalid token")
			return
		}
		userid = info.Userid
		previousRegion = info.Region
	case s.hasCredentials(r):
		// 账号密码登录：客户端送 login=<name>&password=<SHA1>。
		// 命中 gw_account 时绑定该账号的固定 UID（多账号各自独立存档）；
		// 未命中则回退配置单账号，再回退按来源 IP 分配 UID。
		uid, ok := s.authenticate(r)
		if !ok {
			s.rejectLogin(w, r, "invalid credentials")
			return
		}
		userid = uid
	default:
		// 兼容旧部署：客户端不带凭据时沿用「按来源 IP 分配固定 UID」的
		// 设备身份模式，保证局域网/Radmin 多客户端与既有存档继续可用。
		userid = s.useridForRemote(r.RemoteAddr)
	}
	if userid <= 0 {
		s.rejectLogin(w, r, "missing userid")
		return
	}
	if banned, err := s.userBan(r.Context(), userid); err != nil {
		loginErrors.Inc()
		s.log.Error("检查封禁状态失败", "userid", userid, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	} else if banned.Active {
		s.writeBannedLogin(w, r, userid, banned)
		return
	}
	region, err := s.gameLoginRegion(r, userid, previousRegion)
	if err != nil {
		s.log.Error("读取游戏语言偏好失败", "userid", userid, "err", err)
		http.Error(w, "game locale unavailable", http.StatusInternalServerError)
		return
	}
	info := TokenInfo{Userid: userid, IssuedAt: time.Now().Unix(), Region: region}
	ttl := time.Duration(s.cfg.TokenTTL) * 24 * time.Hour
	expires := time.Now().Add(ttl).Unix()
	advHost := s.advertiseHostForRequest(r)
	var token, logintoken, xml string
	if clientPlainHTTP(r) {
		// 旧版 CN 客户端会把 token 当 URI 片段使用，不能包含 '|' 或 '/'。
		// 这里沿用旧后端的 32hex token / 48hex logintoken，并登记到同一 SQLite。
		token = NewLegacyToken()
		logintoken = NewLegacyLoginToken()
		if err := s.saveLoginTokens(r.Context(), token, logintoken, info, ttl); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				if banned, berr := s.userBan(r.Context(), userid); berr == nil && banned.Active {
					s.writeBannedLogin(w, r, userid, banned)
					return
				}
			}
			loginErrors.Inc()
			s.log.Error("保存兼容登录凭据失败", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		xml = fmt.Sprintf(legacyLoginXMLTpl,
			token, advHost, s.cfg.AdvertisePort,
			region, userid, logintoken, expires)
	} else {
		token = NewToken(userid)
		// HTTPS 作者通道继续使用 4 段 logintoken。realtime 认证只认 gw_token 里的
		// 签发记录，因此它必须和 token 一样登记，否则客户端拿它接 realtime 会被拒。
		logintoken = NewLogintoken(userid)
		if err := s.saveLoginTokens(r.Context(), token, logintoken, info, ttl); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				if banned, berr := s.userBan(r.Context(), userid); berr == nil && banned.Active {
					s.writeBannedLogin(w, r, userid, banned)
					return
				}
			}
			loginErrors.Inc()
			s.log.Error("保存登录凭据失败", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		xml = fmt.Sprintf(loginXMLTpl,
			advHost, s.cfg.AdvertisePort,
			region, s.cfg.ServerName, userid,
			token, logintoken, expires)
	}
	loginIssued.Inc()
	if r.TLS == nil {
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(xml)))
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(xml))
	s.log.Info("登录",
		"method", r.Method, "request_uri", r.RequestURI, "path", r.URL.Path,
		"raw_path", r.URL.RawPath, "remote", r.RemoteAddr,
		"userid", userid, "region", region, "realtime", advHost)
}

// parseLoginForm 解析 query 与 form body，并在「参与了凭据判断却取不出可用凭据」时留痕。
//
// 不变量：只要请求里**出现过**凭据字段（login/password，query 或 body 都算），
// 却最终没能得出可用凭据，就必然落到 default 分支按来源 IP 分配 UID ——
// 这种情况下必须有一条 warn，否则用户看到的是「登进去了，但不是我的号」，
// 日志里没有任何痕迹。
//
// 完全不带任何凭据字段的老请求（纯设备身份）保持静默：那是既有的兼容路径，
// 不是退化，打 warn 只会把日志变成噪音。
func (s *LoginServer) parseLoginForm(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBody)
	bodyErr := r.ParseForm()

	// query 的转义错误会被 ParseForm 静默吞掉（出错的那一对参数直接丢弃），
	// 与有没有 body 无关，也不体现在它返回的错误里，所以要单独判一次。
	// 两处错误来源不同、排查方向也不同，必须用不同文案分开报。
	if queryErr := queryParseError(r); queryErr != nil {
		s.log.Warn("登录 URL query 解析失败，出错的参数已被丢弃",
			"remote", r.RemoteAddr, "path", r.URL.Path,
			"query_keys", queryKeys(r.URL.Query()),
			"raw_query_len", len(r.URL.RawQuery), "err", queryErr)
	} else if bodyErr != nil {
		s.log.Warn("登录请求的参数解析失败，出错的参数已被丢弃",
			"remote", r.RemoteAddr, "path", r.URL.Path,
			"content_type", r.Header.Get("Content-Type"), "err", bodyErr)
	}

	// login_token.php 是免密续登路径，只从 URL query 读取 token；
	// 下面的账号密码告警不适用于它，但上面的 query 解析错误仍要保留。
	if strings.Contains(r.URL.Path, "login_token.php") {
		return
	}

	// login=return2 是旧客户端显式请求按来源地址分配 UID 的兼容路径，
	// 不是「凭据不完整」，不要为它制造假告警。
	if strings.TrimSpace(r.URL.Query().Get("login")) == "return2" {
		return
	}

	hasBody := r.ContentLength != 0 || len(r.TransferEncoding) > 0
	queryHas := queryHasCredentialField(r)
	bodyHas := hasCredentialField(r.PostForm)

	if hasBody {
		switch {
		case len(r.PostForm) == 0:
			// body 一点表单都没解析出来（JSON、chunked 畸形、超限等）。
			// 但 query 里可能有完整凭据（如老客户端把 login/password 放 query），
			// 此时登录会成功绑定账号，不能留下「凭据不会被采用」的假告警。
			if hasUsableCredentials(r) {
				return
			}
			s.log.Warn("登录请求带 body 但未解析出表单字段，凭据不会被采用",
				"remote", r.RemoteAddr, "path", r.URL.Path,
				"content_type", r.Header.Get("Content-Type"),
				"content_length", r.ContentLength,
				"transfer_encoding", r.TransferEncoding,
				"parse_err", bodyErr)
			return
		case !bodyHas && !queryHas:
			// body 和 query 都没有凭据字段名（典型是字段名写成 user/pass）。
			s.log.Warn("登录请求的表单字段名不含 login/password，凭据不会被采用",
				"remote", r.RemoteAddr, "path", r.URL.Path,
				"content_type", r.Header.Get("Content-Type"),
				"post_form_keys", formKeys(r.PostForm),
				"query_keys", queryKeys(r.URL.Query()))
			return
		}
	} else if !queryHas {
		// 既没 body 也没凭据字段：既有的按设备身份分配路径，保持静默。
		return
	}

	if hasUsableCredentials(r) {
		return
	}

	// 凭据字段出现过，但取不出可用的（只带 login、只带 password、值只有空白…）。
	// 一定会走 default，必须留痕。
	s.log.Warn("登录凭据不完整，未能得出可用账号，将按来源地址分配 UID",
		"remote", r.RemoteAddr, "path", r.URL.Path,
		"content_type", r.Header.Get("Content-Type"),
		"content_length", r.ContentLength,
		"post_form_keys", formKeys(r.PostForm),
		"query_keys", queryKeys(r.URL.Query()))
}

// queryParseError 单独解析 URL query，只用于把「query 编码错误」与 body 错误分开。
// ParseForm 内部对 query 的错误只体现在它的返回值里、且与 body 错误混在一起，
// 两者来源不同、排查方向也不同，所以要单独判一次。
func queryParseError(r *http.Request) error {
	if r.URL.RawQuery == "" {
		return nil
	}
	_, err := url.ParseQuery(r.URL.RawQuery)
	return err
}

// queryHasCredentialField 判断 URL query 里是否出现过 login/password 字段。
func queryHasCredentialField(r *http.Request) bool {
	q := r.URL.Query()
	return q.Has("login") || q.Has("password")
}

// queryKeys 返回 query 的字段名，用于日志定位（不输出取值）。
func queryKeys(q url.Values) []string {
	if len(q) == 0 {
		return nil
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// hasCredentialField 判断表单里是否出现任一账号密码字段名。
//
// 不含 token：免密续登只接受 URL query 的 token，body 里的 token 不参与判断，
// 否则会给这条「不从 body 取 token」的边界留下误导性日志。
func hasCredentialField(form url.Values) bool {
	if len(form) == 0 {
		return false
	}
	return form.Has("login") || form.Has("password")
}

// hasUsableCredentials 判断这次请求是否真能取出账号密码（query 或 body 均可）。
func hasUsableCredentials(r *http.Request) bool {
	login := loginParam(r, "login")
	password := loginParam(r, "password")
	return login != "" && login != "return2" && password != ""
}

// formKeys 只返回表单字段名，用于日志定位「字段名不对」，不泄漏取值。
func formKeys(form url.Values) []string {
	if len(form) == 0 {
		return nil
	}
	keys := make([]string, 0, len(form))
	for k := range form {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// hasCredentials 报告这次请求是否携带了账号密码。
//
// 4.0.25034 客户端带凭据；旧部署/测试客户端可能不带（纯设备身份）。
// 只有真的带了凭据才走账号校验，避免把「没填账号」误判成「密码错」。
func (s *LoginServer) hasCredentials(r *http.Request) bool {
	login := strings.TrimSpace(loginParam(r, "login"))
	return login != "" && login != "return2" && strings.TrimSpace(loginParam(r, "password")) != ""
}

// loginParam 读登录参数，URL query 与 POST form body 一视同仁。
//
// 客户端可能把 login/password 放在 query（老客户端）或放在 form body（新封装）。
// 只读 query 会让 body 里的凭据被静默忽略，登录请求落到「按来源 IP 分配 UID」
// 的兼容分支，表现为「后台建好账号却登不到该账号上」。
//
// 「query 优先」按每个 key 独立、以 **TrimSpace 后非空**为准，不用
// URL.Query().Has：
//   - 有些封装会先拼出 `?login=&password=` 再把真实凭据放进 body，把空值算作
//     「query 已表态」会让凭据被丢弃、重新落回按 IP 分号；
//   - 但纯空白（`?login=%20`）同样没有意义，若不跳过，body 里的真实凭据就永远
//     读不到，结果是 200 + 别人的号且零日志。
//
// 因此判定口径是「去掉首尾空白后还有内容」，空串与纯空白都视为未指定。
func loginParam(r *http.Request, key string) string {
	if v := strings.TrimSpace(r.URL.Query().Get(key)); v != "" {
		return v
	}
	if r.Form != nil {
		return strings.TrimSpace(r.Form.Get(key))
	}
	return ""
}

// passwordCredentialsValid 按「账号表优先、配置账号兜底」校验密码。
//
// 账号表命中时只认该账号保存的 SHA1，配置账号密码不能顶替账号登录
// （否则服主知道配置密码就能登进任何玩家账号）。
func (s *LoginServer) passwordCredentialsValid(ctx context.Context, login, password string) bool {
	if login == "" || login == "return2" || password == "" {
		return false
	}
	if account, found := s.lookupAccount(ctx, login); found {
		// 被停用的账号一律拒绝，即使密码正确。
		if account.Status == store.AccountStatusDisabled {
			return false
		}
		return subtle.ConstantTimeCompare(
			[]byte(strings.ToLower(password)), []byte(account.PasswordSHA1)) == 1
	}
	if s.cfg.LoginAccount == "" || s.cfg.LoginPassword == "" {
		return false
	}
	if !strings.EqualFold(login, s.cfg.LoginAccount) {
		return false
	}
	want := fmt.Sprintf("%x", sha1.Sum([]byte(s.cfg.LoginPassword)))
	got := strings.ToLower(password)
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// authenticate 校验凭据并解析本次登录绑定的 userid：
// 账号库命中时用账号的固定 UID（多账号各自独立存档）；
// 配置账号（兼容旧部署）仍按来源 IP 解析。
func (s *LoginServer) authenticate(r *http.Request) (int64, bool) {
	login := strings.TrimSpace(loginParam(r, "login"))
	password := strings.TrimSpace(loginParam(r, "password"))
	if login == "return2" {
		// 旧版明文 HTTP 引导探测：不带密码，只在兼容口接受。
		if !clientPlainHTTP(r) {
			return 0, false
		}
		uid := s.useridForRemote(r.RemoteAddr)
		return uid, uid > 0
	}
	if !s.passwordCredentialsValid(r.Context(), login, password) {
		return 0, false
	}
	return s.authenticateCredentials(r.Context(), r.RemoteAddr, login, password)
}

func (s *LoginServer) authenticateCredentials(ctx context.Context, remote, login, password string) (int64, bool) {
	if !s.passwordCredentialsValid(ctx, login, password) {
		return 0, false
	}
	if account, found := s.lookupAccount(ctx, login); found {
		return account.Userid, true
	}
	uid := s.useridForRemote(remote)
	return uid, uid > 0
}

// lookupAccount 查玩家账号；存储不可用或查询失败按「未注册」处理，
// 以便配置单账号模式继续可用（查询失败会记错误日志）。
func (s *LoginServer) lookupAccount(ctx context.Context, username string) (store.Account, bool) {
	if s.store == nil || username == "" {
		return store.Account{}, false
	}
	account, found, err := s.store.LookupAccount(ctx, username)
	if err != nil {
		if s.log != nil {
			s.log.Error("账号查询失败", "err", err)
		}
		return store.Account{}, false
	}
	return account, found
}

// tokenLoginInfo 用网关 token 存储校验免密续登 token。
//
// 免密续登的 token **只从 URL query 读**：这是既有的客户端契约，本改动不改它。
// 把 token 也扩成接受 body 会扩大鉴权接受面（多一个凭据来源），
// 属于需要单独 spec 与测试的行为变更，不在「登录凭据解析」的范围内。
func (s *LoginServer) tokenLoginInfo(r *http.Request) (TokenInfo, bool) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		return TokenInfo{}, false
	}
	info, found, err := s.store.LookupToken(r.Context(), token)
	if err != nil || !found {
		return TokenInfo{}, false
	}
	return info, true
}

func (s *LoginServer) userBan(ctx context.Context, userid int64) (store.Ban, error) {
	storage, ok := s.store.(*SQLiteStore)
	if !ok || storage == nil || storage.DB == nil {
		return store.Ban{}, nil
	}
	banned, err := storage.DB.PlayerBan(ctx, userid)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Ban{}, nil
	}
	return banned, err
}

func (s *LoginServer) saveLoginTokens(ctx context.Context, token, logintoken string, info TokenInfo, ttl time.Duration) error {
	if err := s.store.SaveToken(ctx, token, info, ttl); err != nil {
		return err
	}
	if err := s.store.SaveToken(ctx, logintoken, info, ttl); err != nil {
		_ = s.store.DeleteToken(context.WithoutCancel(ctx), token)
		return err
	}
	return nil
}

func (s *LoginServer) writeBannedLogin(w http.ResponseWriter, r *http.Request, userid int64, ban store.Ban) {
	region := strings.TrimSpace(s.cfg.Region)
	if region == "" {
		region = "CN"
	}
	// 4.0.25034 的 error=7 仍需 region；明文兼容口使用 response 根节点。
	reply := struct {
		XMLName xml.Name
		Success bool   `xml:"success,attr"`
		Error   int    `xml:"error"`
		Region  string `xml:"region"`
		Reason  string `xml:"block_reason"`
	}{XMLName: xml.Name{Local: "logon"}, Error: 7, Region: region, Reason: ban.Message()}
	plain := clientPlainHTTP(r)
	if plain {
		reply.XMLName.Local = "response"
	}
	body, err := xml.Marshal(reply)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if plain {
		body = append([]byte(xml.Header), body...)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.Header().Set("Pragma", "no-cache")
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	s.log.Info("封禁玩家拒绝登录",
		"method", r.Method, "remote", r.RemoteAddr,
		"userid", userid, "region", region)
}

func (s *LoginServer) rejectLogin(w http.ResponseWriter, r *http.Request, reason string) {
	loginErrors.Inc()
	s.log.Warn("登录被拒绝",
		"reason", reason, "remote", r.RemoteAddr, "path", r.URL.Path,
		"login", loginParam(r, "login"))
	xml := loginFailedXML
	if clientPlainHTTP(r) {
		xml = legacyLoginFailedXML
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(xml)))
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(xml))
}

// NewToken 生成 4 段 token：hex(32B)|unix|userid|base64(168B)。
// 整串是 RC4 密钥，客户端会在 realtime 握手时回传。
func NewToken(userid int64) string {
	var h [32]byte
	_, _ = rand.Read(h[:])
	var b [168]byte
	_, _ = rand.Read(b[:])
	return strings.Join([]string{
		hex.EncodeToString(h[:]),
		strconv.FormatInt(time.Now().Unix(), 10),
		strconv.FormatInt(userid, 10),
		base64.StdEncoding.EncodeToString(b[:]),
	}, "|")
}

// NewLegacyToken 生成旧版 CN 客户端使用的 32 位十六进制 token。
func NewLegacyToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// NewLegacyLoginToken 生成旧版 CN 客户端使用的 48 位十六进制 logintoken。
func NewLegacyLoginToken() string {
	var b [24]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// NewLogintoken 生成登录 XML 使用的短 token，供辅助 realtime 通道认证。
// 该 token 同时作为 RC4 密钥；第三段是玩家 uid。
func NewLogintoken(userid int64) string {
	var s [6]byte
	_, _ = rand.Read(s[:])
	var t [8]byte
	_, _ = rand.Read(t[:])
	return strings.Join([]string{
		"local",
		hex.EncodeToString(s[:]),
		strconv.FormatInt(userid, 10),
		hex.EncodeToString(t[:]),
	}, "|")
}

// ---- 局域网/Radmin 多账号：按来源 IP 分配 userid ----

func (s *LoginServer) useridForRemote(remote string) int64 {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	base := s.cfg.UseridStart
	if base <= 0 {
		base = 1000001
	}
	// 本机保持原固定 UID，避免现有存档换号。
	if host == "" || host == "127.0.0.1" || host == "::1" || host == "localhost" {
		return base
	}
	if storage, ok := s.store.(*SQLiteStore); ok {
		if err := s.ipUID.importLegacy(storage.DB, base); err != nil {
			s.log.Error("导入旧 IP 映射失败", "err", err)
			return 0
		}
		uid, err := storage.DB.UseridForIP(context.Background(), host, base)
		if err != nil {
			// 禁止降级到独立序号，否则可能误入其他玩家档案。
			s.log.Error("分配来源 IP 的玩家 UID 失败", "err", err)
			return 0
		}
		return uid
	}
	return s.ipUID.uid(host, base, s.log)
}

const defaultIPUIDFile = store.DefaultIPUIDFile

// 生产环境只导入旧文件，之后统一使用 SQLite。内存存储仍使用原文件实现。
func (t *ipUIDTable) importLegacy(db *store.DB, base int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.loaded {
		return nil
	}
	if err := db.ImportIPUIDs(context.Background(), t.path, base); err != nil {
		return err
	}
	t.loaded = true
	return nil
}

type ipUIDTable struct {
	mu     sync.Mutex
	path   string
	byHost map[string]int64
	loaded bool
	// persistable 表示允许写盘：只有「文件不存在（首次运行）」或「读表成功」才置真。
	persistable bool
	// saveBlockedLogged 保证「本次运行不落盘」只记一条 Error，不随每个新 IP 刷屏。
	saveBlockedLogged bool
	// readFile/renameFile 默认用 os.ReadFile/os.Rename，测试注入以模拟读失败与备份失败。
	readFile   func(name string) ([]byte, error)
	renameFile func(oldpath, newpath string) error
}

// newIPUIDTable 按配置解析映射表路径；未配置时用工作目录下的默认文件名。
func newIPUIDTable(cfg config.Gateway) *ipUIDTable {
	path := cfg.UseridMapFile
	if path == "" {
		path = defaultIPUIDFile
	}
	return &ipUIDTable{path: path, byHost: map[string]int64{}, readFile: os.ReadFile, renameFile: os.Rename}
}

// uid 返回 host 的 userid；没有条目时取表中最大值 +1（不低于 base），并写回磁盘。
func (t *ipUIDTable) uid(host string, base int64, log *slog.Logger) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.loadLocked(log)
	if uid, ok := t.byHost[host]; ok && uid > 0 {
		return uid
	}
	max := base
	for _, v := range t.byHost {
		if v > max {
			max = v
		}
	}
	uid := max + 1
	t.byHost[host] = uid
	// 写盘失败不回滚内存：本次登录已按这个 userid 发 token，回滚会让同一进程内前后换号。
	t.saveLocked(log)
	log.Info("LAN 账号分配", "ip", host, "userid", uid)
	return uid
}

// loadLocked 只在首次分配时读一次盘，并决定本次运行能否写盘。
// 只有「文件不存在（首次运行）」和「读表成功」允许写；读不出时磁盘上的表可能完好，
// 若按空表发号后无条件写回，整张旧表会被覆盖成单行，其它 IP 的历史 userid 全部丢失。
func (t *ipUIDTable) loadLocked(log *slog.Logger) {
	if t.loaded {
		return
	}
	t.loaded = true
	readFile := t.readFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	b, err := readFile(t.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// 首次运行：没有旧表可丢，正常建表。
			t.persistable = true
			return
		}
		log.Error("读取 LAN userid 映射表失败，按空表发号且本次运行不写盘",
			"path", t.path, "err", err)
		return
	}
	var m map[string]int64
	if err := json.Unmarshal(b, &m); err != nil {
		log.Error("LAN userid 映射表损坏，按空表发号", "path", t.path, "err", err)
		t.persistable = t.backupCorruptLocked(log)
		return
	}
	if m != nil {
		t.byHost = m
	}
	t.persistable = true
}

// backupCorruptLocked 把损坏的表改名留证，只有改名成功才允许以空表重建；
// 改名失败说明坏文件还占着位，此时写盘等于覆盖唯一的历史线索，必须继续禁止写。
func (t *ipUIDTable) backupCorruptLocked(log *slog.Logger) bool {
	renameFile := t.renameFile
	if renameFile == nil {
		renameFile = os.Rename
	}
	backup := t.path + ".corrupt-" + strconv.FormatInt(time.Now().Unix(), 10)
	// 同一秒内重复备份（崩溃循环重启）时补纳秒后缀：os.Rename 会覆盖已存在的目标，
	// 覆盖上一份备份等于销毁唯一的历史线索。
	if _, err := os.Stat(backup); err == nil {
		backup += "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	if err := renameFile(t.path, backup); err != nil {
		log.Error("备份损坏的 LAN userid 映射表失败，本次运行不写盘",
			"path", t.path, "backup", backup, "err", err)
		return false
	}
	log.Error("损坏的 LAN userid 映射表已改名备份，将以空表重建",
		"path", t.path, "backup", backup)
	return true
}

// saveLocked 把整张表原子写回；失败只记录，不影响已经分配的 userid。
// 读表没成功时跳过写盘：此时内存表不代表磁盘旧表，写回就是把它覆盖成单行。
func (t *ipUIDTable) saveLocked(log *slog.Logger) {
	if !t.persistable {
		if !t.saveBlockedLogged {
			t.saveBlockedLogged = true
			log.Error("LAN userid 映射表本次运行不会落盘，重启后这些 IP 可能换号",
				"path", t.path)
		}
		return
	}
	b, err := json.MarshalIndent(t.byHost, "", "  ")
	if err != nil {
		log.Error("序列化 LAN userid 映射表失败", "path", t.path, "err", err)
		return
	}
	if err := writeFileAtomic(t.path, b, 0o644); err != nil {
		log.Error("写入 LAN userid 映射表失败，重启后该 IP 可能换号", "path", t.path, "err", err)
	}
}

// writeFileAtomic 先在同目录写临时文件并 Sync，再 rename 覆盖目标文件。
// 直接覆盖时进程若在写入中途退出会留下截断 JSON，下次启动整张表被判坏清零。
// Windows 上 os.Rename 走 MoveFileEx(MOVEFILE_REPLACE_EXISTING)，可覆盖已存在文件；
// 目标被其他进程独占打开时 rename 会失败，此时保留旧文件并返回错误，由调用方记录。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir, base := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	f, err := os.CreateTemp(dir, base+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	// rename 成功后 tmp 已不存在；保留兜底清理，避免失败路径留下临时文件。
	defer func() { _ = os.Remove(tmp) }()
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
