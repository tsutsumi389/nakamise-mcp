package oauth

import (
	"strings"
	"testing"
	"time"
)

func TestPublicOnly(t *testing.T) {
	for address, ok := range map[string]bool{
		"93.184.216.34:443": true, "[2606:4700::1]:443": true,
		"93.184.216.34:80": false, "127.0.0.1:443": false, "10.0.0.1:443": false, "169.254.169.254:443": false, "100.64.0.1:443": false,
		"[::1]:443": false, "[fd00::1]:443": false, "[::ffff:10.0.0.1]:443": false, "[64:ff9b::a00:1]:443": false,
	} {
		if err := publicOnly("tcp", address, nil); (err == nil) != ok {
			t.Errorf("%s: %v", address, err)
		}
	}
}

func TestSealIsBound(t *testing.T) {
	secret := strings.Repeat("k", 32)
	a, err := newSealer(secret, "https://seller.example")
	if err != nil {
		t.Fatal(err)
	}
	b, err := newSealer(secret, "https://admin.example")
	if err != nil {
		t.Fatal(err)
	}
	v, err := a.seal("code", "x", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	var got string
	if _, err := a.open("code", v, &got); err != nil || got != "x" {
		t.Errorf("開けません: %v", err)
	}
	if _, err := a.open("token", v, &got); err == nil {
		t.Error("別の用途で開けます")
	}
	if _, err := b.open("code", v, &got); err == nil {
		t.Error("別のサーバーで開けます")
	}
	old, _ := a.seal("code", "x", time.Now().Add(-time.Second))
	if _, err := a.open("code", old, &got); err == nil {
		t.Error("期限が切れても開けます")
	}
	if _, err := newSealer("short", ""); err == nil {
		t.Error("短い秘密の値を使えます")
	}
}

func TestClientIsShownSafely(t *testing.T) {
	c := aiClient{Name: "\u202eAI\n" + strings.Repeat("あ", 100), RedirectURIs: []string{"https://claude.ai/api/mcp/auth_callback"}}
	if err := c.check(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.Name, "AIあ") || len([]rune(c.Name)) != maxNameRunes+1 {
		t.Errorf("名前 = %q", c.Name)
	}
	if c.allows("https://claude.ai:8443/api/mcp/auth_callback") {
		t.Error("端末の外では、ポートの違いを許しません")
	}
	local := aiClient{RedirectURIs: []string{"http://localhost/callback"}}
	if !local.allows("http://localhost:3118/callback") || local.allows("http://localhost:3118/other") || local.allows("http://127.0.0.1:3118/callback") {
		t.Error("端末の中の戻り先の比べ方が違います")
	}
}
