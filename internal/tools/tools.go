// Package tools は、各サービスのAPIを、AIが使う道具として見せる。
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	identityv1 "github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/identity/v1"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/tsutsumi389/nakamise-mcp/internal/api"
)

// User は、つないだ人と、AIに任せた範囲。
type User struct {
	Viewer   *identityv1.Viewer
	Token    string // APIを呼ぶための、短い期限のトークン
	Level    Level
	Personal bool   // お客さまの個人情報を見せてよいか
	Client   string // つないだAIの名前
}

const userKey = "nakamise.user"

// Info は、u を要求に結び付ける形にする。
func Info(u *User, expires time.Time) *auth.TokenInfo {
	return &auth.TokenInfo{UserID: u.Viewer.GetAccountId(), Expiration: expires, Extra: map[string]any{userKey: u}}
}

// UserOf は、要求の人を返す。いなければ nil。
func UserOf(info *auth.TokenInfo) *User {
	if info == nil {
		return nil
	}
	u, _ := info.Extra[userKey].(*User)
	return u
}

// Servers は、任せた範囲ごとの MCP サーバー。範囲の外の道具は、一覧にも出さず、呼べない。
type Servers map[Level]*mcp.Server

// New は、kind の人のための MCP サーバーを作る。
func New(kind Kind, version string, caller api.Caller, log *slog.Logger) (Servers, error) {
	entries, ok := catalog[kind]
	if !ok {
		return nil, fmt.Errorf("tools: %q は使えません。seller か admin です", kind)
	}
	files, err := api.Files()
	if err != nil {
		return nil, err
	}
	servers := Servers{}
	for _, level := range []Level{Read, Write, Critical} {
		s := mcp.NewServer(&mcp.Implementation{Name: "nakamise-" + string(kind), Title: titles[kind], Version: version}, &mcp.ServerOptions{
			Instructions: instructions[kind] + commonInstructions,
			Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
			PageSize:     200,
			// 道具の一覧は任せた範囲で変わるので、途中の機器に使い回させない。
			SetCacheable: func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) { c.CacheScope = "private" },
		})
		s.AddTool(whoami, h{log: log, name: whoami.Name, run: me}.handle)
		for _, e := range entries {
			if e.level > level {
				continue
			}
			m, err := find(files, e.method)
			if err != nil {
				return nil, err
			}
			tool, err := toolOf(e, m)
			if err != nil {
				return nil, err
			}
			s.AddTool(tool, h{log: log, name: tool.Name, run: func(ctx context.Context, u *User, input json.RawMessage) ([]byte, error) {
				return caller.Call(ctx, m, u.Token, input, u.Personal)
			}}.handle)
		}
		if level >= taskLevel {
			addTasks(s, kind)
		}
		servers[level] = s
	}
	return servers, nil
}

var titles = map[Kind]string{Seller: "nakamise 出店者", Admin: "nakamise 運営"}

// find は「catalog.CatalogService/GetProduct」の形の名前から、APIを探す。
func find(files *protoregistry.Files, name string) (protoreflect.MethodDescriptor, error) {
	pkg, rest, _ := strings.Cut(name, ".")
	service, method, _ := strings.Cut(rest, "/")
	d, err := files.FindDescriptorByName(protoreflect.FullName("nakamise." + pkg + ".v1." + service))
	if err != nil {
		return nil, fmt.Errorf("tools: %s: %w", name, err)
	}
	if s, ok := d.(protoreflect.ServiceDescriptor); ok {
		if m := s.Methods().ByName(protoreflect.Name(method)); m != nil {
			return m, nil
		}
	}
	return nil, fmt.Errorf("tools: %s が定義にありません", name)
}

func toolOf(e entry, m protoreflect.MethodDescriptor) (*mcp.Tool, error) {
	schema, err := api.Schema(m.Input())
	if err != nil {
		return nil, err
	}
	lines := []string{e.title + "。"}
	if e.level == Critical {
		lines[0] = "【重要】" + lines[0]
	}
	for _, l := range []string{api.Comment(m), e.note} {
		if l != "" {
			lines = append(lines, l)
		}
	}
	name := snake(string(m.Name()))
	destructive := e.level == Critical || e.note == replaces
	closed := false
	return &mcp.Tool{
		Name: name, Title: e.title, Description: strings.Join(lines, "\n"), InputSchema: schema,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: e.level == Read, DestructiveHint: &destructive, OpenWorldHint: &closed},
	}, nil
}

func snake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if unicode.IsUpper(r) && i > 0 {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

var whoami = &mcp.Tool{
	Name: "whoami", Title: "使っている人と、任された範囲",
	Description: "使っている人の名前、扱える店舗か運営の役割、AIに任された範囲、いまの時刻を返します。",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
	Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(bool)},
}

// LevelNames は、任せた範囲の呼び名。
var LevelNames = map[Level]string{Read: "見るだけ", Write: "日々の登録と変更まで", Critical: "お金や元に戻せない操作まで"}

func me(_ context.Context, u *User, _ json.RawMessage) ([]byte, error) {
	return json.Marshal(map[string]any{
		"account_id": u.Viewer.GetAccountId(), "name": u.Viewer.GetName(), "email": u.Viewer.GetEmail(),
		"shop_ids": append([]string{}, u.Viewer.GetShopIds()...), "roles": append([]string{}, u.Viewer.GetRoles()...),
		"level": LevelNames[u.Level], "personal_information": u.Personal,
		"now": time.Now().In(jst).Format(time.RFC3339),
	})
}

var jst = time.FixedZone("JST", 9*60*60)

// h は、1つの道具の呼び出しを受け、結果と記録を残す。
type h struct {
	log  *slog.Logger
	name string
	run  func(context.Context, *User, json.RawMessage) ([]byte, error)
}

func (h h) handle(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	u := UserOf(req.Extra.TokenInfo)
	if u == nil {
		return nil, errors.New("ログインが必要です")
	}
	ctx, span := otel.Tracer("nakamise-mcp").Start(ctx, "tool "+h.name)
	defer span.End()
	started := time.Now()
	b, err := h.run(ctx, u, req.Params.Arguments)
	// 入力と結果は、個人情報を含むので残さない。
	log := h.log.With("tool", h.name, "account_id", u.Viewer.GetAccountId(), "client", u.Client, "ms", time.Since(started).Milliseconds())
	if err == nil {
		log.InfoContext(ctx, "AIが操作しました")
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil
	}
	span.SetStatus(codes.Error, "")
	message := "いまは利用できません。変更の途中だったときは、先にいまの状態を確かめてください。"
	var refused *api.Error
	var input *api.InputError
	switch {
	case errors.As(err, &refused):
		message = refused.Error()
		log.InfoContext(ctx, "AIの操作が断られました", "code", refused.Code)
	case errors.As(err, &input):
		message = input.Error()
		log.InfoContext(ctx, "AIの操作の入力が正しくありません")
	default:
		log.ErrorContext(ctx, "AIの操作を行えませんでした", "error", err)
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: message}}}, nil
}
