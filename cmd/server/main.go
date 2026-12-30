// server は、AIが出店者か運営の仕事をするための MCP サーバー。
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tsutsumi389/nakamise-contracts/gen/go/nakamise/identity/v1/identityv1connect"
	"github.com/tsutsumi389/nakamise-service-kit/client"
	"github.com/tsutsumi389/nakamise-service-kit/config"
	"github.com/tsutsumi389/nakamise-service-kit/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/tsutsumi389/nakamise-mcp/internal/api"
	"github.com/tsutsumi389/nakamise-mcp/internal/oauth"
	"github.com/tsutsumi389/nakamise-mcp/internal/tools"
)

const (
	version       = "1.0.0"
	identityLimit = 10 * time.Second
	readLimit     = 30 * time.Second
	shutdownLimit = 20 * time.Second
)

// settings は、環境変数から読む設定。
type settings struct {
	Kind         tools.Kind // seller か admin。identity に登録した名前は「<Kind>-mcp」にする
	PublicURL    string
	IdentityURL  string
	APIURL       string
	ClientSecret string
	SealKey      string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("MCP サーバーを終了します", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	var c settings
	var kind string
	for key, to := range map[string]*string{
		"KIND": &kind, "PUBLIC_URL": &c.PublicURL, "IDENTITY_URL": &c.IdentityURL, "API_URL": &c.APIURL, "CLIENT_SECRET": &c.ClientSecret, "SEAL_KEY": &c.SealKey,
	} {
		v, err := config.Require(key)
		if err != nil {
			return err
		}
		*to = v
	}
	c.Kind = tools.Kind(kind)
	log, shutdown, err := telemetry.Setup(ctx, kind+"-mcp")
	if err != nil {
		return err
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = shutdown(sctx)
	}()
	h, err := handler(c, log)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: readLimit, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	ln, err := net.Listen("tcp", ":"+config.Get("PORT", "8080"))
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	log.InfoContext(ctx, "MCP サーバーを開始しました")
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownLimit)
	defer cancel()
	return srv.Shutdown(sctx)
}

// handler は、すべての入口を組み立てる。
func handler(c settings, log *slog.Logger) (http.Handler, error) {
	servers, err := tools.New(c.Kind, version, api.Caller{URL: c.APIURL, HTTP: client.NewHTTPClient()}, log)
	if err != nil {
		return nil, err
	}
	login := identityv1connect.NewLoginServiceClient(client.NewHTTPClient(), c.IdentityURL, connect.WithInterceptors(basicAuth(string(c.Kind)+"-mcp", c.ClientSecret)))
	o, err := oauth.New(oauth.Config{Kind: c.Kind, PublicURL: c.PublicURL, SealKey: c.SealKey, Login: login, Log: log})
	if err != nil {
		return nil, fmt.Errorf("設定: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	o.Handle(mux)
	mux.Handle("/mcp", o.Require(mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if u := tools.UserOf(auth.TokenInfoFromContext(r.Context())); u != nil {
			return servers[u.Level]
		}
		return nil
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, Logger: log, PropagateRequestCancellation: true})))
	// 他のサイトの画面から操作されるのを防ぐ。
	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		protected.ServeHTTP(w, r.WithContext(ctx))
	}), nil
}

func basicAuth(name, secret string) connect.UnaryInterceptorFunc {
	value := "Basic " + base64.StdEncoding.EncodeToString([]byte(name+":"+secret))
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx, cancel := context.WithTimeoutCause(ctx, identityLimit, errors.New("identity の応答がありません"))
			defer cancel()
			req.Header().Set("Authorization", value)
			return next(ctx, req)
		}
	}
}
