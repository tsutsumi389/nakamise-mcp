package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	registrationTTL = 365 * 24 * time.Hour
	maxClientBytes  = 32 << 10
	maxRedirects    = 10
	maxNameRunes    = 60
)

// aiClient は、つなごうとしているAI。
type aiClient struct {
	Name         string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
}

// check は、登録の内容を確かめ、名前を画面に出せる形にする。
func (c *aiClient) check() error {
	if len(c.RedirectURIs) == 0 || len(c.RedirectURIs) > maxRedirects {
		return errors.New("redirect_uris が正しくありません")
	}
	for _, r := range c.RedirectURIs {
		if _, err := redirectOf(r); err != nil {
			return err
		}
	}
	c.Name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) { // 文字の向きを変えて、別の名前に見せるのを防ぐ
			return -1
		}
		return r
	}, c.Name))
	if utf8.RuneCountInString(c.Name) > maxNameRunes {
		c.Name = string([]rune(c.Name)[:maxNameRunes]) + "…"
	}
	return nil
}

// redirectOf は、戻り先として使えるURLを読む。https か、使う人の端末の中だけを許す。
func redirectOf(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil || len(s) > 1024 || u.Host == "" || u.User != nil || u.Fragment != "" || strings.ContainsAny(s, "; \r\n\t'\"") ||
		(u.Scheme != "https" && (u.Scheme != "http" || !loopback(u))) {
		return nil, errors.New("redirect_uris は、https か、端末の中（http://localhost など）だけを使えます")
	}
	return u, nil
}

func loopback(u *url.URL) bool {
	return u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
}

// allows は、戻り先が登録と同じかを返す。端末の中では、毎回変わるポートの違いを許す（RFC 8252）。
func (c *aiClient) allows(redirect string) bool {
	if slices.Contains(c.RedirectURIs, redirect) {
		return true
	}
	u, err := redirectOf(redirect)
	if err != nil || !loopback(u) || u.Scheme != "http" {
		return false
	}
	return slices.ContainsFunc(c.RedirectURIs, func(r string) bool {
		a, err := redirectOf(r)
		return err == nil && a.Scheme == u.Scheme && a.Hostname() == u.Hostname() && a.EscapedPath() == u.EscapedPath() && a.RawQuery == u.RawQuery
	})
}

// clients は、つなごうとしているAIを、2通りの client_id から調べる。
//
// https のURLは、そこに置かれた説明を読む（Client ID Metadata Document）。それ以外は、register が渡した値。
type clients struct {
	seal *sealer
	http *http.Client
}

func newClients(s *sealer) *clients {
	dialer := &net.Dialer{Timeout: 5 * time.Second, Control: publicOnly}
	return &clients{seal: s, http: &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DialContext: dialer.DialContext, TLSHandshakeTimeout: 5 * time.Second, MaxResponseHeaderBytes: 64 << 10, DisableKeepAlives: true},
		// 別の場所へ移されると、誰の説明か分からなくなる。
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// publicOnly は、client_id のURLを使って、社内のサービスにつながせることを防ぐ。
// 名前を調べた後のアドレスで確かめるので、名前の指す先を途中で変えても通らない。
func publicOnly(_, address string, _ syscall.RawConn) error {
	a, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := a.Addr().Unmap()
	if a.Port() != 443 || !ip.IsGlobalUnicast() || ip.IsPrivate() || slices.ContainsFunc(reserved, func(p netip.Prefix) bool { return p.Contains(ip) }) {
		return errors.New("oauth: 公開されていない場所にはつなぎません")
	}
	return nil
}

var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("2002::/16"),
}

func (c *clients) register(a aiClient) (string, error) {
	return c.seal.seal("client", a, time.Now().Add(registrationTTL))
}

func (c *clients) find(ctx context.Context, id string) (*aiClient, error) {
	var a aiClient
	if !strings.HasPrefix(id, "https://") {
		_, err := c.seal.open("client", id, &a)
		return &a, err
	}
	u, err := url.Parse(id)
	if err != nil || len(id) > 1024 || u.Path == "" || u.Path == "/" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("client_id が正しくありません")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oauth: client_id の読み取り: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxClientBytes))
	if err != nil {
		return nil, fmt.Errorf("oauth: client_id の読み取り: %w", err)
	}
	doc := struct {
		ID string `json:"client_id"`
		*aiClient
	}{aiClient: &a}
	if res.StatusCode != http.StatusOK || json.Unmarshal(b, &doc) != nil || doc.ID != id {
		return nil, fmt.Errorf("oauth: client_id の説明が正しくありません（%s）", res.Status)
	}
	return &a, a.check()
}
