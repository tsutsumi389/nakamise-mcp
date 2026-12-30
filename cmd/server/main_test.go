package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	identityv1 "github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/identity/v1"
	"github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/identity/v1/identityv1connect"

	"github.com/tsutsumi389/nakamise-mcp/internal/tools"
)

// identity は、identity サービスの代わり。ログイン画面は、すぐに戻り先へ移す。
type identity struct {
	identityv1connect.UnimplementedLoginServiceHandler
	callback string

	mu       sync.Mutex
	sessions map[string]bool
	again    bool // 二段階認証の設定を1回はさむ
	denied   bool
}

func (i *identity) start() *identityv1.StartLoginResponse {
	return &identityv1.StartLoginResponse{AuthorizationUrl: i.callback + "/login/callback?code=c&state=s", LoginToken: "login"}
}

func (i *identity) StartLogin(_ context.Context, r *connect.Request[identityv1.StartLoginRequest]) (*connect.Response[identityv1.StartLoginResponse], error) {
	if name, secret, _ := (&http.Request{Header: r.Header()}).BasicAuth(); name != "seller-mcp" || secret != "local-only" {
		return nil, connect.NewError(connect.CodeUnauthenticated, nil)
	}
	return connect.NewResponse(i.start()), nil
}

func (i *identity) CompleteLogin(_ context.Context, r *connect.Request[identityv1.CompleteLoginRequest]) (*connect.Response[identityv1.CompleteLoginResponse], error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if r.Msg.GetLoginToken() != "login" || r.Msg.GetState() != "s" {
		return nil, connect.NewError(connect.CodeUnauthenticated, nil)
	}
	if i.denied {
		return nil, connect.NewError(connect.CodePermissionDenied, nil)
	}
	if i.again {
		i.again = false
		return connect.NewResponse(&identityv1.CompleteLoginResponse{SecondFactor: i.start()}), nil
	}
	i.sessions["session"] = true
	return connect.NewResponse(&identityv1.CompleteLoginResponse{SessionToken: "session", Viewer: viewer}), nil
}

var viewer = &identityv1.Viewer{AccountId: "a1", Name: "<b>花子</b>", Email: "shop1@example.com", ShopIds: []string{"s1"}}

func (i *identity) IssueToken(_ context.Context, r *connect.Request[identityv1.IssueTokenRequest]) (*connect.Response[identityv1.IssueTokenResponse], error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.sessions[r.Msg.GetSessionToken()] {
		return nil, connect.NewError(connect.CodeUnauthenticated, nil)
	}
	return connect.NewResponse(&identityv1.IssueTokenResponse{AccessToken: &identityv1.AccessToken{Value: "jwt"}, Viewer: viewer}), nil
}

func (i *identity) Logout(_ context.Context, r *connect.Request[identityv1.LogoutRequest]) (*connect.Response[identityv1.LogoutResponse], error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.sessions, r.Msg.GetSessionToken())
	return connect.NewResponse(&identityv1.LogoutResponse{}), nil
}

func (i *identity) loggedIn() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.sessions["session"]
}

type world struct {
	*httptest.Server
	identity *identity
	calls    chan string // APIに届いた要求
}

func start(t *testing.T) *world {
	t.Helper()
	w := &world{identity: &identity{sessions: map[string]bool{}}, calls: make(chan string, 10)}
	mux := http.NewServeMux()
	mux.Handle(identityv1connect.NewLoginServiceHandler(w.identity))
	mux.HandleFunc("POST /nakamise.order.v1.OrderService/GetShopOrder", func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.calls <- r.Header.Get("Authorization") + " " + string(b)
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write([]byte(`{"order":{"orderNumber":"N1","newField":1,"shippingAddress":{"recipientName":"山田","prefecture":"東京都","phoneNumber":"0312345678"},
			"sellerOrder":{"lines":[{"skuId":"k1","customizations":[{"quantity":"1","answers":[{"option":"名入れ","value":"太郎","text":true},{"option":"のし","value":"あり"}]}]}]}}}`))
	})
	mux.HandleFunc("POST /nakamise.order.v1.OrderService/CancelShopOrder", func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusBadRequest)
		_, _ = rw.Write([]byte(`{"code":"failed_precondition","message":"発送した後は取り消せません"}`))
	})
	backend := httptest.NewServer(mux)
	t.Cleanup(backend.Close)

	var h http.Handler
	w.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { h.ServeHTTP(rw, r) }))
	t.Cleanup(w.Close)
	w.identity.callback = w.URL
	var err error
	h, err = handler(settings{
		Kind: tools.Seller, PublicURL: w.URL, IdentityURL: backend.URL, APIURL: backend.URL, ClientSecret: "local-only", SealKey: strings.Repeat("k", 32),
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// browser は、使う人のブラウザー。AIの戻り先には移らず、そのURLを返す。
func browser(t *testing.T) *http.Client {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, CheckRedirect: func(r *http.Request, _ []*http.Request) error {
		if r.URL.Path == "/ai" {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}

const redirect = "http://127.0.0.1:9999/ai"

var flowID = regexp.MustCompile(`name="flow" value="([^"]+)"`)

// open は、許可の画面までを開く。
func open(t *testing.T, b *http.Client, target string) (status int, body string) {
	t.Helper()
	res, err := b.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(raw)
}

// answer は、許可の画面で答え、AIへの戻り先を返す。
func answer(t *testing.T, w *world, b *http.Client, body string, form url.Values) *url.URL {
	t.Helper()
	m := flowID.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("許可の画面ではありません: %s", body)
	}
	form.Set("flow", m[1])
	res, err := b.PostForm(w.URL+"/consent", form)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	u, err := res.Location()
	if err != nil {
		t.Fatalf("AIへ戻りません: %s", res.Status)
	}
	return u
}

// connectAI は、AIのアプリと同じ手順でつなぐ。
func connectAI(t *testing.T, w *world, form url.Values) (*mcp.ClientSession, error) {
	t.Helper()
	h, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		RedirectURL:                     redirect,
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{ClientName: "試しのAI", RedirectURIs: []string{redirect}}},
		AuthorizationCodeFetcher: func(_ context.Context, a *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			b := browser(t)
			_, body := open(t, b, a.URL)
			for _, want := range []string{"試しのAI", "127.0.0.1:9999", "&lt;b&gt;花子&lt;/b&gt;"} {
				if !strings.Contains(body, want) {
					t.Errorf("許可の画面に %s がありません", want)
				}
			}
			q := answer(t, w, b, body, form).Query()
			if q.Get("error") != "" {
				return nil, errors.New(q.Get("error"))
			}
			return &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: w.URL + "/mcp", OAuthHandler: h, MaxRetries: -1}, nil)
	if err == nil {
		t.Cleanup(func() { _ = s.Close() })
	}
	return s, err
}

func call(t *testing.T, s *mcp.ClientSession, name string, args any) (string, bool) {
	t.Helper()
	res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

func names(t *testing.T, s *mcp.ClientSession) (out []string) {
	t.Helper()
	for tool, err := range s.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, tool.Name)
	}
	return out
}

func TestConnectAndUse(t *testing.T) {
	w := start(t)
	w.identity.again = true
	s, err := connectAI(t, w, url.Values{"answer": {"allow"}, "level": {"3"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, s); len(got) != 50 || !slices.Contains(got, "close_shop") {
		t.Errorf("道具 = %d %v", len(got), got)
	}
	if got, _ := call(t, s, "whoami", nil); !strings.Contains(got, `"shop_ids":["s1"]`) {
		t.Errorf("whoami = %s", got)
	}

	got, failed := call(t, s, "get_shop_order", map[string]any{"shop_id": "s1", "seller_order_id": "o1"})
	if failed {
		t.Fatal(got)
	}
	if sent := <-w.calls; sent != `Bearer jwt {"shopId":"s1","sellerOrderId":"o1"}` && sent != `Bearer jwt {"shopId":"s1", "sellerOrderId":"o1"}` {
		t.Errorf("APIへの要求 = %s", sent)
	}
	for _, hidden := range []string{"山田", "0312345678", "太郎"} {
		if strings.Contains(got, hidden) {
			t.Errorf("個人情報 %s が見えます: %s", hidden, got)
		}
	}
	for _, want := range []string{"東京都", "あり", "N1", "total_yen"} { // 空の項目も返す
		if !strings.Contains(got, want) {
			t.Errorf("%s がありません: %s", want, got)
		}
	}

	if got, failed := call(t, s, "cancel_shop_order", map[string]any{"shop_id": "s1"}); !failed || !strings.Contains(got, "発送した後は取り消せません") {
		t.Errorf("断られた理由が伝わりません: %s", got)
	}
	if got, failed := call(t, s, "get_shop_order", map[string]any{"shopp": "s1"}); !failed || !strings.Contains(got, "shopp") {
		t.Errorf("入力の間違いが伝わりません: %s", got)
	}
	if got, failed := call(t, s, "get_shop_order", map[string]any(nil)); failed {
		t.Errorf("引数がないときに失敗します: %s", got)
	}
}

func TestLevelIsEnforced(t *testing.T) {
	w := start(t)
	s, err := connectAI(t, w, url.Values{"answer": {"allow"}, "level": {"1"}, "personal": {"1"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, s); slices.Contains(got, "cancel_shop_order") || slices.Contains(got, "ship_shipment") || !slices.Contains(got, "get_shop_order") {
		t.Errorf("道具 = %v", got)
	}
	if _, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: "cancel_shop_order"}); err == nil {
		t.Error("見るだけなのに取り消せます")
	}
	if got, _ := call(t, s, "get_shop_order", map[string]any{"shop_id": "s1"}); !strings.Contains(got, "山田") || !strings.Contains(got, "太郎") {
		t.Errorf("許した個人情報が見えません: %s", got)
	}
}

func TestDeny(t *testing.T) {
	w := start(t)
	if _, err := connectAI(t, w, url.Values{"answer": {"deny"}}); err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Errorf("err = %v", err)
	}
	if w.identity.loggedIn() {
		t.Error("断ったのにログインが残っています")
	}
}

// post は、フォームを送り、JSON の応答を返す。
func post(t *testing.T, target string, form url.Values) (int, map[string]any) {
	t.Helper()
	res, err := http.PostForm(target, form)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out := map[string]any{}
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func register(t *testing.T, w *world, uri string) (int, string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"client_name": "AI", "redirect_uris": []string{uri}})
	res, err := http.Post(w.URL+"/register", "application/json", strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out struct {
		ID string `json:"client_id"`
	}
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out.ID
}

const verifier = "0123456789012345678901234567890123456789012"

func authorizeURL(w *world, id string, change url.Values) string {
	h := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {id}, "redirect_uri": {redirect}, "state": {"x"}, "resource": {w.URL + "/mcp"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(h[:])}, "code_challenge_method": {"S256"},
	}
	for k := range change {
		q.Set(k, change.Get(k))
	}
	return w.URL + "/authorize?" + q.Encode()
}

func TestCodeIsBoundAndUsedOnce(t *testing.T) {
	w := start(t)
	_, id := register(t, w, "http://127.0.0.1/ai") // ポートは、つなぐたびに変わってよい
	b := browser(t)
	_, body := open(t, b, authorizeURL(w, id, nil))
	form := url.Values{"answer": {"allow"}, "level": {"2"}}
	back := answer(t, w, b, body, form)
	if back.Query().Get("state") != "x" || back.Query().Get("iss") != w.URL {
		t.Errorf("戻り先 = %s", back)
	}
	good := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "client_id": {id}, "redirect_uri": {redirect}, "code_verifier": {verifier}}
	for k, v := range map[string]string{"code_verifier": strings.Repeat("a", 43), "client_id": "other", "redirect_uri": redirect + "2", "code": "x", "resource": "https://other.example/mcp"} {
		bad := url.Values{}
		for key := range good {
			bad.Set(key, good.Get(key))
		}
		bad.Set(k, v)
		if status, _ := post(t, w.URL+"/token", bad); status != http.StatusBadRequest {
			t.Errorf("%s が違うのに %d", k, status)
		}
	}
	status, out := post(t, w.URL+"/token", good)
	if status != http.StatusOK || out["scope"] != "read write" {
		t.Fatalf("token = %d %v", status, out)
	}
	if status, _ := use(t, w, out["access_token"].(string)); status != http.StatusOK {
		t.Errorf("使えません: %d", status)
	}
	if status, out := post(t, w.URL+"/token", good); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Errorf("2回目 = %d %v", status, out)
	}
	if status, header := use(t, w, out["access_token"].(string)); status != http.StatusUnauthorized || !strings.Contains(header, "/.well-known/oauth-protected-resource/mcp") {
		t.Errorf("code が2回使われたのに、つながりが残っています: %d %s", status, header)
	}
}

func use(t *testing.T, w *world, token string) (int, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, w.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	return res.StatusCode, res.Header.Get("WWW-Authenticate")
}

func TestRevoke(t *testing.T) {
	w := start(t)
	_, id := register(t, w, redirect)
	b := browser(t)
	_, body := open(t, b, authorizeURL(w, id, nil))
	back := answer(t, w, b, body, url.Values{"answer": {"allow"}})
	_, out := post(t, w.URL+"/token", url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "client_id": {id}, "redirect_uri": {redirect}, "code_verifier": {verifier}})
	if out["scope"] != "read" {
		t.Errorf("範囲を選ばないときは、見るだけにします: %v", out)
	}
	if status, _ := post(t, w.URL+"/revoke", url.Values{"token": {out["access_token"].(string)}}); status != http.StatusOK || w.identity.loggedIn() {
		t.Errorf("終えられません: %d", status)
	}
}

func TestAuthorizeRefuses(t *testing.T) {
	w := start(t)
	_, id := register(t, w, redirect)
	for name, change := range map[string]url.Values{
		"知らないAI":  {"client_id": {"x"}},
		"社内のURL":  {"client_id": {"https://127.0.0.1/client.json"}},
		"登録と違う場所": {"redirect_uri": {"https://evil.example/ai"}},
	} {
		if status, body := open(t, browser(t), authorizeURL(w, id, change)); status != http.StatusBadRequest || strings.Contains(body, "evil.example") {
			t.Errorf("%s: %d", name, status)
		}
	}
	for want, change := range map[string]url.Values{
		"invalid_request": {"code_challenge_method": {"plain"}},
		"invalid_target":  {"resource": {"https://other.example/mcp"}},
	} {
		res, err := browser(t).Get(authorizeURL(w, id, change))
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if u, err := res.Location(); err != nil || u.Query().Get("error") != want {
			t.Errorf("%s: %v", want, u)
		}
	}
	for _, uri := range []string{"http://evil.example/ai", "javascript:alert(1)", "https://a.example/#x", "https://u:p@a.example/", "https://a.example/;script-src"} {
		if status, _ := register(t, w, uri); status != http.StatusBadRequest {
			t.Errorf("%s を登録できます", uri)
		}
	}

	w.identity.denied = true
	if status, body := open(t, browser(t), authorizeURL(w, id, nil)); status != http.StatusForbidden || !strings.Contains(body, "このアカウントでは使えません") {
		t.Errorf("使えない人 = %d", status)
	}
}

// 範囲は、AIが求めたものより広げない。別のログインの画面からも答えられない。
func TestConsentIsBound(t *testing.T) {
	w := start(t)
	_, id := register(t, w, redirect)
	b := browser(t)
	_, body := open(t, b, authorizeURL(w, id, url.Values{"scope": {"read"}}))
	if strings.Contains(body, `value="3"`) || strings.Contains(body, `name="personal"`) {
		t.Error("求めていない範囲を選べます")
	}
	res, err := b.PostForm(w.URL+"/consent", url.Values{"answer": {"allow"}, "flow": {"other"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("別の画面から答えられます: %d", res.StatusCode)
	}
	back := answer(t, w, b, body, url.Values{"answer": {"allow"}, "level": {"3"}, "personal": {"1"}})
	_, out := post(t, w.URL+"/token", url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "client_id": {id}, "redirect_uri": {redirect}, "code_verifier": {verifier}})
	if out["scope"] != "read" {
		t.Errorf("範囲が広がりました: %v", out)
	}
}

func TestLoginIsRequired(t *testing.T) {
	w := start(t)
	status, header := use(t, w, "x")
	if status != http.StatusUnauthorized || !strings.Contains(header, "resource_metadata=") {
		t.Errorf("%d %s", status, header)
	}
}
