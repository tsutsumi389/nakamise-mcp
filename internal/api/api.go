// Package api は、各サービスのAPIを、名前と JSON で呼ぶ。
//
// APIの形は nakamise-contracts から作った api.binpb で知る。APIごとのコードは書かない。
package api

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

const (
	callTimeout = 15 * time.Second
	maxResponse = 8 << 20
)

//go:embed api.binpb
var descriptors []byte

// Files は、すべてのAPIの形を読む。
func Files() (*protoregistry.Files, error) {
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(descriptors, &set); err != nil {
		return nil, fmt.Errorf("api: 定義の読み取り: %w", err)
	}
	files, err := protodesc.NewFiles(&set)
	if err != nil {
		return nil, fmt.Errorf("api: 定義の読み取り: %w", err)
	}
	return files, nil
}

// Error は、サービスが返したエラー。Message は、呼び出し元に見せてよい文。
type Error struct{ Code, Message string }

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// InputError は、入力の形が正しくないこと。
type InputError struct{ err error }

func (e *InputError) Error() string {
	return "入力の形が正しくありません: " + e.err.Error()
}

// Caller は、APIの入口につなぐ。
type Caller struct {
	URL  string // APIの入口
	HTTP *http.Client
}

// Call は、token の人として m を呼ぶ。input と戻り値は JSON で、項目の名前は定義のまま（shop_id の形）。
// 0 や空の項目も省かずに返す。personal が false なら、お客さまの個人情報を隠す。
func (c Caller) Call(ctx context.Context, m protoreflect.MethodDescriptor, token string, input json.RawMessage, personal bool) ([]byte, error) {
	in := dynamicpb.NewMessage(m.Input())
	if len(input) > 0 && string(input) != "null" { // 引数がないとき、null を送るAIもある
		if err := protojson.Unmarshal(input, in); err != nil {
			return nil, &InputError{err}
		}
	}
	body, err := protojson.Marshal(in)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	target := fmt.Sprintf("%s/%s/%s", strings.TrimSuffix(c.URL, "/"), m.Parent().FullName(), m.Name())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Authorization", "Bearer "+token)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("api: %s: %w", m.FullName(), err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("api: %s: %w", m.FullName(), err)
	}
	if len(b) > maxResponse {
		return nil, errors.New("api: 応答が大きすぎます")
	}
	if res.StatusCode != http.StatusOK {
		var e struct{ Code, Message string }
		if json.Unmarshal(b, &e) != nil || e.Code == "" {
			return nil, fmt.Errorf("api: %s: %s", m.FullName(), res.Status)
		}
		return nil, &Error{Code: e.Code, Message: e.Message}
	}
	out := dynamicpb.NewMessage(m.Output())
	// サービスが先に新しくなり、知らない項目が増えていても読めるようにする。
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, out); err != nil {
		return nil, fmt.Errorf("api: %s: 応答の読み取り: %w", m.FullName(), err)
	}
	if !personal {
		mask(out)
	}
	return protojson.MarshalOptions{UseProtoNames: true, EmitDefaultValues: true}.Marshal(out)
}
