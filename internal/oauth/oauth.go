// Package oauth は、AIが使う人のログインを通してつなぐための、OAuth 2.1 の入口。
//
// ログインは identity に任せ、済んだら、AIに任せる範囲を使う人に選んでもらう。AIには、identity の
// ログインを続けるための値を暗号にして渡す。このサーバーは何も保存しない。
// ログインの期限と取り消しは identity が決め、道具を使うたびに確かめる。
package oauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	identityv1 "github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/identity/v1"
	"github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/identity/v1/identityv1connect"

	"github.com/tsutsumi389/nakamise-mcp/internal/tools"
)

const (
	flowTTL = 10 * time.Minute
	codeTTL = time.Minute
	// AIに渡す値の最長の期限。実際の期限は identity が決め、それより早く切れる。
	tokenTTL     = 7 * 24 * time.Hour
	maxFormBytes = 64 << 10
)

// 任せる範囲の名前。
const (
	scopeRead     = "read"
	scopeWrite    = "write"
	scopeCritical = "critical"
	scopePersonal = "personal"
)

var scopes = []string{scopeRead, scopeWrite, scopeCritical, scopePersonal}

// Config は、入口の設定。
type Config struct {
	Kind      tools.Kind
	PublicURL string // このサーバーのURL。末尾の / は付けない
	SealKey   string
	Login     identityv1connect.LoginServiceClient // 名前と秘密の値を付けて呼ぶもの
	Log       *slog.Logger
}

// Server は、ログインと許可を受け持つ。
type Server struct {
	Config
	seal    *sealer
	clients *clients
	used    *once
	secure  bool
}

// New は Server を作る。
func New(c Config) (*Server, error) {
	u, err := url.Parse(c.PublicURL)
	if err != nil || u.Host == "" || strings.HasSuffix(c.PublicURL, "/") {
		return nil, errors.New("PUBLIC_URL が正しくありません")
	}
	s, err := newSealer(c.SealKey, c.PublicURL)
	if err != nil {
		return nil, err
	}
	return &Server{Config: c, seal: s, clients: newClients(s), used: &once{seen: map[string]time.Time{}}, secure: u.Scheme == "https"}, nil
}

func (s *Server) resource() string { return s.PublicURL + "/mcp" }

func (s *Server) metadataURL() string {
	return s.PublicURL + "/.well-known/oauth-protected-resource/mcp"
}

// Handle は、入口を mux に加える。
//
//	GET  /.well-known/…    つなぎ方の説明
//	POST /register         AIの登録
//	GET  /authorize        ログインを始める
//	GET  /login/callback   ログイン画面からの戻り先。任せる範囲を選ぶ画面を出す
//	POST /consent          選んだ範囲で、AIへ戻る
//	POST /token            AIに渡す値を出す
//	POST /revoke           AIの側から、つながりを終える
func (s *Server) Handle(mux *http.ServeMux) {
	resource := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource: s.resource(), AuthorizationServers: []string{s.PublicURL}, ScopesSupported: scopes,
		BearerMethodsSupported: []string{"header"}, ResourceName: names[s.Kind],
	})
	mux.Handle("/.well-known/oauth-protected-resource", resource)
	mux.Handle("/.well-known/oauth-protected-resource/mcp", resource)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.metadata)
	mux.HandleFunc("POST /register", s.register)
	mux.HandleFunc("GET /authorize", s.authorize)
	mux.HandleFunc("GET /login/callback", s.callback)
	mux.HandleFunc("POST /consent", s.consent)
	mux.HandleFunc("POST /token", s.token)
	mux.HandleFunc("POST /revoke", s.revoke)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		s.page(w, http.StatusOK, "", view{Title: names[s.Kind], Message: "ClaudeなどのAIに、次のURLを登録してください。", URL: s.resource()})
	})
	mux.HandleFunc("GET /style.css", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = w.Write(style)
	})
}

var names = map[tools.Kind]string{tools.Seller: "nakamise 出店者のAI連携", tools.Admin: "nakamise 運営のAI連携"}

func (s *Server) metadata(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer": s.PublicURL, "authorization_endpoint": s.PublicURL + "/authorize", "token_endpoint": s.PublicURL + "/token",
		"registration_endpoint": s.PublicURL + "/register", "revocation_endpoint": s.PublicURL + "/revoke",
		"scopes_supported": scopes, "response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code"},
		"token_endpoint_auth_methods_supported": []string{"none"}, "revocation_endpoint_auth_methods_supported": []string{"none"},
		"code_challenge_methods_supported":               []string{"S256"},
		"client_id_metadata_document_supported":          true,
		"authorization_response_iss_parameter_supported": true,
	})
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var c aiClient
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxClientBytes)).Decode(&c); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_client_metadata", "JSON を読めません")
		return
	}
	if err := c.check(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
		return
	}
	id, err := s.clients.register(c)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id": id, "client_id_issued_at": time.Now().Unix(), "client_name": c.Name, "redirect_uris": c.RedirectURIs,
		"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code"}, "response_types": []string{"code"},
	})
}

// flow は、ログインの途中の値。暗号にして、使う人のブラウザーの Cookie に置く。
type flow struct {
	ID        string `json:"id"`
	Client    string `json:"client"` // client_id のハッシュ。Cookie に入る長さにする
	Name      string `json:"name"`
	Redirect  string `json:"redirect"`
	State     string `json:"state"`
	Challenge string `json:"challenge"`
	Scope     string `json:"scope"` // AIが求めた範囲。空なら指定なし
	Login     string `json:"login"` // identity の、ログインの途中の値
	Session   string `json:"session"`
}

func hashOf(v string) string {
	h := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// max は、AIが求めた範囲のうち、選べる一番広いもの。
func (f flow) max() tools.Level {
	asked := strings.Fields(f.Scope)
	switch {
	case len(asked) == 0 || slices.Contains(asked, scopeCritical):
		return tools.Critical
	case slices.Contains(asked, scopeWrite):
		return tools.Write
	}
	return tools.Read
}

func (f flow) personal() bool {
	asked := strings.Fields(f.Scope)
	return len(asked) == 0 || slices.Contains(asked, scopePersonal)
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	c, err := s.clients.find(r.Context(), q.Get("client_id"))
	if err != nil {
		s.Log.WarnContext(r.Context(), "つなごうとしたAIを確かめられませんでした", "error", err)
		s.problem(w, http.StatusBadRequest, "つなごうとしたAIを確かめられませんでした。AIの側で、つなぎ直してください。")
		return
	}
	f := flow{ID: randomID(), Client: hashOf(q.Get("client_id")), Name: c.Name, Redirect: q.Get("redirect_uri"), State: q.Get("state"), Challenge: q.Get("code_challenge"), Scope: q.Get("scope")}
	if !c.allows(f.Redirect) { // 登録のない場所へは、エラーも送らない
		s.problem(w, http.StatusBadRequest, "AIの戻り先が、登録と違います。AIの側で、つなぎ直してください。")
		return
	}
	switch {
	case q.Get("response_type") != "code":
		s.back(w, r, f, url.Values{"error": {"unsupported_response_type"}})
		return
	case q.Get("code_challenge_method") != "S256" || len(f.Challenge) != 43 || len(f.State) > 1024 || len(f.Scope) > 256:
		s.back(w, r, f, url.Values{"error": {"invalid_request"}})
		return
	case q.Has("resource") && strings.TrimSuffix(q.Get("resource"), "/") != s.resource():
		s.back(w, r, f, url.Values{"error": {"invalid_target"}})
		return
	}
	res, err := s.Login.StartLogin(r.Context(), connect.NewRequest(&identityv1.StartLoginRequest{}))
	if err != nil {
		s.Log.ErrorContext(r.Context(), "ログインを始められませんでした", "error", err)
		s.back(w, r, f, url.Values{"error": {"temporarily_unavailable"}})
		return
	}
	s.toLogin(w, r, f, res.Msg)
}

// toLogin は、使う人をログイン画面へ移す。
func (s *Server) toLogin(w http.ResponseWriter, r *http.Request, f flow, to *identityv1.StartLoginResponse) {
	f.Login = to.GetLoginToken()
	if err := s.keep(w, f); err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, to.GetAuthorizationUrl(), http.StatusFound)
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	f, err := s.resume(r)
	q := r.URL.Query()
	if err != nil || f.Login == "" || q.Get("code") == "" {
		s.problem(w, http.StatusBadRequest, "ログインの期限が切れました。AIの側で、つなぎ直してください。")
		return
	}
	res, err := s.Login.CompleteLogin(r.Context(), connect.NewRequest(&identityv1.CompleteLoginRequest{LoginToken: f.Login, Code: q.Get("code"), State: q.Get("state")}))
	switch connect.CodeOf(err) {
	case connect.CodePermissionDenied:
		s.problem(w, http.StatusForbidden, "このアカウントでは使えません。登録された運営スタッフだけが使えます。")
		return
	case connect.CodeUnauthenticated, connect.CodeInvalidArgument:
		s.problem(w, http.StatusBadRequest, "ログインの期限が切れました。AIの側で、つなぎ直してください。")
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if again := res.Msg.GetSecondFactor(); again != nil {
		s.toLogin(w, r, *f, again) // 二段階認証を設定してもらい、もう一度ここへ戻る
		return
	}
	f.Login, f.Session = "", res.Msg.GetSessionToken()
	if err := s.keep(w, *f); err != nil {
		s.fail(w, r, err)
		return
	}
	redirect, err := redirectOf(f.Redirect)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	v := view{
		Title: "AIに任せる範囲を選んでください", Flow: f.ID, Client: f.Name, Host: redirect.Host, Local: loopback(redirect),
		Viewer: res.Msg.GetViewer(), Admin: s.Kind == tools.Admin, Personal: f.personal(),
	}
	for _, l := range []tools.Level{tools.Read, tools.Write, tools.Critical} {
		if l <= f.max() {
			v.Levels = append(v.Levels, level{Value: int(l), Name: tools.LevelNames[l], Note: notes[s.Kind][l], Checked: l == min(tools.Write, f.max())})
		}
	}
	// 選んだ後にAIへ戻るので、送り先に加える。
	s.page(w, http.StatusOK, redirect.Scheme+"://"+redirect.Host, v)
}

// grant は、AIに渡す値の中身。
type grant struct {
	ID       string      `json:"id"`
	Session  string      `json:"session"`
	Level    tools.Level `json:"level"`
	Personal bool        `json:"personal"`
	Client   string      `json:"client"`
	Name     string      `json:"name"`
	// 次の2つは、引き換えるまでの間だけ使う。
	Redirect  string `json:"redirect,omitempty"`
	Challenge string `json:"challenge,omitempty"`
}

func (g grant) scope() string {
	out := scopes[:g.Level]
	if g.Personal {
		out = append(slices.Clone(out), scopePersonal)
	}
	return strings.Join(out, " ")
}

func (s *Server) consent(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	f, err := s.resume(r)
	// 別の画面で始めたログインと取り違えないよう、画面に入れた番号でも確かめる。
	if err != nil || f.Session == "" || subtle.ConstantTimeCompare([]byte(f.ID), []byte(r.PostFormValue("flow"))) != 1 || !s.used.take("flow "+f.ID, time.Now().Add(flowTTL)) {
		s.problem(w, http.StatusBadRequest, "画面の期限が切れました。AIの側で、つなぎ直してください。")
		return
	}
	s.forget(w)
	if r.PostFormValue("answer") != "allow" {
		s.end(r.Context(), f.Session)
		s.back(w, r, *f, url.Values{"error": {"access_denied"}})
		return
	}
	g := grant{ID: randomID(), Session: f.Session, Client: f.Client, Name: f.Name, Redirect: f.Redirect, Challenge: f.Challenge, Level: tools.Read}
	for _, l := range []tools.Level{tools.Write, tools.Critical} {
		if r.PostFormValue("level") == fmt.Sprint(int(l)) && l <= f.max() {
			g.Level = l
		}
	}
	g.Personal = r.PostFormValue("personal") == "1" && f.personal()
	code, err := s.seal.seal("code", g, time.Now().Add(codeTTL))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.Log.InfoContext(r.Context(), "AIをつなぎました", "client", f.Name, "scope", g.scope())
	s.back(w, r, *f, url.Values{"code": {code}})
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); t != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "フォームの形で送ってください")
		return
	}
	p := r.PostForm
	if p.Get("grant_type") != "authorization_code" {
		writeError(w, http.StatusBadRequest, "unsupported_grant_type", "authorization_code だけを使えます")
		return
	}
	if p.Has("resource") && strings.TrimSuffix(p.Get("resource"), "/") != s.resource() {
		writeError(w, http.StatusBadRequest, "invalid_target", "resource が違います")
		return
	}
	var g grant
	expires, err := s.seal.open("code", p.Get("code"), &g)
	if err != nil || g.Client != hashOf(p.Get("client_id")) || g.Redirect != p.Get("redirect_uri") ||
		subtle.ConstantTimeCompare([]byte(hashOf(p.Get("code_verifier"))), []byte(g.Challenge)) != 1 {
		writeError(w, http.StatusBadRequest, "invalid_grant", "code が正しくないか、期限が切れています")
		return
	}
	if !s.used.take("code "+g.ID, expires) {
		s.end(r.Context(), g.Session) // 2回使われたのは盗まれたおそれがあるので、つながりごと終える
		writeError(w, http.StatusBadRequest, "invalid_grant", "code は1回だけ使えます")
		return
	}
	g.Redirect, g.Challenge = "", ""
	t, err := s.seal.seal("token", g, time.Now().Add(tokenTTL))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"access_token": t, "token_type": "Bearer", "expires_in": int(tokenTTL.Seconds()), "scope": g.scope()})
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	var g grant
	if _, err := s.seal.open("token", r.PostFormValue("token"), &g); err == nil {
		s.end(r.Context(), g.Session)
	}
	w.WriteHeader(http.StatusOK) // 知らない値でも成功にする（RFC 7009）
}

// end は、identity のログインを終える。
func (s *Server) end(ctx context.Context, session string) {
	_, err := s.Login.Logout(ctx, connect.NewRequest(&identityv1.LogoutRequest{SessionToken: session}))
	if err != nil && connect.CodeOf(err) != connect.CodeUnauthenticated {
		s.Log.ErrorContext(ctx, "ログインを終えられませんでした", "error", err)
	}
}

// Require は、つながりを確かめてから next を呼ぶ。ログインがなければ、つなぎ方を添えて断る。
func (s *Server) Require(next http.Handler) http.Handler {
	return auth.RequireBearerToken(s.verify, &auth.RequireBearerTokenOptions{ResourceMetadataURL: s.metadataURL()})(next)
}

// verify は、毎回 identity に尋ねる。ログアウト、役割と店舗の変更が、すぐに反映される。
func (s *Server) verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	var g grant
	expires, err := s.seal.open("token", token, &g)
	if err != nil {
		return nil, auth.ErrInvalidToken
	}
	res, err := s.Login.IssueToken(ctx, connect.NewRequest(&identityv1.IssueTokenRequest{SessionToken: g.Session}))
	if connect.CodeOf(err) == connect.CodeUnauthenticated {
		return nil, auth.ErrInvalidToken
	}
	if err != nil {
		s.Log.ErrorContext(ctx, "トークンを取得できませんでした", "error", err)
		return nil, errors.New("いまは利用できません")
	}
	return tools.Info(&tools.User{
		Viewer: res.Msg.GetViewer(), Token: res.Msg.GetAccessToken().GetValue(), Level: g.Level, Personal: g.Personal, Client: g.Name,
	}, expires), nil
}

// back は、AIへ戻る。
func (s *Server) back(w http.ResponseWriter, r *http.Request, f flow, v url.Values) {
	u, err := redirectOf(f.Redirect)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	q := u.Query()
	for k := range v {
		q.Set(k, v.Get(k))
	}
	if f.State != "" {
		q.Set("state", f.State)
	}
	q.Set("iss", s.PublicURL)
	u.RawQuery = q.Encode()
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

func (s *Server) cookie() string {
	if s.secure {
		return "__Host-" + string(s.Kind) + "-mcp-flow"
	}
	return string(s.Kind) + "-mcp-flow"
}

func (s *Server) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: s.cookie(), Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode})
}

func (s *Server) keep(w http.ResponseWriter, f flow) error {
	v, err := s.seal.seal("flow", f, time.Now().Add(flowTTL))
	if err != nil {
		return err
	}
	if len(v) > 3800 { // ブラウザーは、4KBを超える Cookie を捨てる
		return errors.New("oauth: AIの登録の内容が長すぎます")
	}
	s.setCookie(w, v, int(flowTTL.Seconds()))
	return nil
}

func (s *Server) forget(w http.ResponseWriter) { s.setCookie(w, "", -1) }

func (s *Server) resume(r *http.Request) (*flow, error) {
	c, err := r.Cookie(s.cookie())
	if err != nil {
		return nil, err
	}
	var f flow
	_, err = s.seal.open("flow", c.Value, &f)
	return &f, err
}

// once は、同じ値が2回使われたことに気づくために、期限まで覚える。
type once struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func (o *once) take(id string, until time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	for k, t := range o.seen {
		if now.After(t) {
			delete(o.seen, k)
		}
	}
	if _, ok := o.seen[id]; ok {
		return false
	}
	o.seen[id] = until
	return true
}

//go:embed page.html style.css
var files embed.FS

var (
	pages    = template.Must(template.ParseFS(files, "page.html"))
	style, _ = files.ReadFile("style.css")
)

type view struct {
	Title, Message, URL string

	Flow, Client, Host string
	Local              bool // AIが、使う人の端末の中で動いている
	Viewer             *identityv1.Viewer
	Admin              bool
	Levels             []level
	Personal           bool
}

type level struct {
	Value      int
	Name, Note string
	Checked    bool
}

var notes = map[tools.Kind]map[tools.Level]string{
	tools.Seller: {
		tools.Read:     "注文、商品、在庫、売上などを調べます。何も変えません。",
		tools.Write:    "商品と在庫の登録、発送の登録、お客さまへの返事などもします。",
		tools.Critical: "注文の取消と返金、返品の検品、商品の販売の終了、退店などもします。",
	},
	tools.Admin: {
		tools.Read:     "店舗、注文、支払い、会計などを調べます。何も変えません。",
		tools.Write:    "出店と商品の審査、販売の停止、相談と通報への対応などもします。",
		tools.Critical: "出店者への送金の承認、注文の取消と返金、スタッフの役割の変更、退店などもします。",
	},
}

// page は画面を出す。to は、画面から送った後に移ってよい場所。
func (s *Server) page(w http.ResponseWriter, status int, to string, v view) {
	h := w.Header()
	h.Set("Content-Security-Policy", strings.TrimSpace("default-src 'none'; style-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self' "+to))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Type", "text/html; charset=utf-8")
	if s.secure {
		h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
	w.WriteHeader(status)
	if err := pages.Execute(w, v); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		s.Log.Error("画面を出せませんでした", "error", err)
	}
}

func (s *Server) problem(w http.ResponseWriter, status int, message string) {
	s.page(w, status, "", view{Title: "つなげませんでした", Message: message})
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	s.Log.ErrorContext(r.Context(), "AIをつなぐ途中で失敗しました", "error", err)
	s.problem(w, http.StatusServiceUnavailable, "いまは利用できません。しばらくしてから、つなぎ直してください。")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}
