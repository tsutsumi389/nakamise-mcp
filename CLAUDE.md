# nakamise-mcp

@README.md

## 検査

```sh
make check
go test -race -run TestConnectAndUse ./cmd/server  # 1つだけ試す
```

- テストは、identity とAPIの代わりを中で動かすので、用意は要りません。本物とつないだ確認は、nakamise-platform の `make up` と `make e2e`（`e2e/mcp_test.go`）で行います。
- 許可の画面を変えたら、スマートフォンの幅とPCの幅の両方を見ます。

## コードの場所

- `internal/tools/table.go`: 道具の一覧、任せる範囲、AIへの説明。画面に操作を足したら、ここにも足す。
- `internal/tools/prompts.go`: 特集作りのように、いくつもの道具を使う仕事の頼み方。
- `internal/tools/tools.go`: 道具の組み立てと、呼び出しの記録。
- `internal/api`: APIの呼び出し（`api.go`）、入力の形（`schema.go`）、個人情報を隠すこと（`mask.go`）。`api.binpb` は `make generate` が作る。
- `internal/oauth`: ログイン、許可の画面、AIに渡す値。
- `cmd/server/main.go`: 組み立て。`main_test.go` は、AIのアプリと同じ手順でつないで確かめる。

## 書き方

- 道具の説明は、nakamise-contracts のコメントから作ります。説明が足りないときは、まず contracts のコメントを直します。
- 新しいAPIが増えると `TestEveryAPIIsConsidered` が失敗します。`table.go` に足すか、道具にしない理由と一緒に `tools_test.go` に書きます。
- お金が動く、権限が変わる、元に戻せないのどれかに当たる操作は `Critical` にします。
- お客さまの個人情報を返す型が増えたら、`mask.go` に足します。
- 入力、結果、トークン、`code` をログに出しません。
- コメント、エラーの文、コミットの文は日本語で書きます。

## 他のリポジトリと合わせる変更

- APIが変わったら `go get github.com/tsutsumi389/nakamise-contracts@<コミットID>` と `make generate` を実行し、`api.binpb` もコミットします。版は、タグではなくコミットIDで指定します。
- 動きを変えたら、main に入った後のコミットIDを [nakamise-platform](https://github.com/tsutsumi389/nakamise-platform) の `compose.yaml` の `seller-mcp` に書きます。書くまで `make up` には反映されません。
- main に入れる前に全体で試すときは、nakamise-platform で `MCP_SRC=../nakamise-mcp make up` と `make e2e` を実行します。
