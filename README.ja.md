# par-mcp

[English](README.md) | 日本語

[Par](https://github.com/par-team/par-lang) で [Model Context Protocol](https://modelcontextprotocol.io/) (MCP) サーバーを書くためのライブラリです。

- トランスポート: **stdio** と **Streamable HTTP**（ステートレス、JSON 応答）
- 対応プロトコル版: `2025-11-25`, `2025-06-18`, `2025-03-26`
- v1 の機能: `initialize` / `ping` / `tools/list` / `tools/call`（テキスト結果）

> Par は実験的な言語で、リリースもバージョン固定もありません。
> 動作確認は par-lang `5a96833`（2026-12-02 の main）で行っています。

## 使い方

`Par.toml`:

```toml
[package]
name = "my-server"

[dependencies]
mcp = "github.com/sukhi-social/par-mcp"   # またはローカルパス "../par-mcp"
```

`src/Main.par`:

```par
module Main

import {
  @core/Json
  @mcp/Mcp
  @mcp/Stdio
}

def Echo = Mcp.TextTool(
  "echo", "Returns the given text unchanged.",
  Mcp.Schema(*(("text") Mcp.StringProp("Text to echo back"))),
  box [args] Json.Object(Json.Field("text", Json.String)).parse(args),
)

def Main : ! = Stdio.Serve(Mcp.Server("echo-server", "0.1.0", *(Echo)))
```

時間のかかるツールは `Mcp.StreamingTool` で作ります。ハンドラーが返す `Run` は、`.progress(message)` を何回か出してから `.done result` で終わります。クライアントが `progressToken` を付けていれば、各 `.progress` が `notifications/progress` として送られます。呼び出しは並行に処理されるので、遅い呼び出しが他を止めることはありません（`examples/gateway-demo` の `wait` を参照）。

時計・long-poll・イベントの受信など、裏で動き続ける処理は `Worker`（`Worker.Loop` / `Worker.Every`）として `Stdio.ServeWith` に渡します。ツールとは `@core/Cell` で状態を共有します。stdin が閉じると、実行中のリクエストを最後まで処理し、各ワーカーを次のチェックポイントで止めてから終了します（`examples/gateway-demo` の `ticks` を参照）。

ツールのハンドラーは `box [Json] Try<String, String>` です。引数は `@core/Json` の `Json.Format`
（`Json.Field`, `Json.And` など）でパースします。`.err message` を返すと、プロトコルエラーではなく
`isError: true` のツール結果としてクライアントに返ります（モデルが読んで自分で直せるようにするためです）。

HTTP で提供する場合は `Stdio.Serve(server)` を `HttpTransport.Serve(server, "127.0.0.1:8080")` に置き換えるだけです。

## API

| モジュール | 名前 | 説明 |
|---|---|---|
| `Mcp` | `Server(name, version, tools)` / `ServerWithInstructions(...)` | サーバー定義 |
| | `TextTool(name, description, schema, handler)` | テキストを返すツール |
| | `ToolWithMeta(...)`, `Caller(meta)` | `_meta` を受け取るツール／ゲートウェイが渡した呼び出し元を読む |
| | `Tool(...)` | `List<Content>` を返すツール |
| | `Schema(props)`, `StringProp(desc)`, `NumberProp(desc)`, `Obj(pairs)` | JSON Schema / JSON の組み立て |
| | `Handle(server, json)` / `HandleText(server, text)` | トランスポート非依存のディスパッチャ（純粋関数） |
| `Stdio` | `Serve(server)` | 1行1メッセージ。stdout には応答以外を書きません |
| `HttpTransport` | `Serve(server, address)` / `ServeWithOrigins(server, address, origins)` | `POST /mcp`。下記参照 |
| `Remote` | `Tool(name, description, schema, url)` / `PostJson(url, json)` | 引数を JSON で HTTP POST し、応答本文を結果として返すツール（他言語で実装する用） |
| `JsonText` | `Encode(json)`, `Number(float)` | 整数を `7.0` ではなく `7` と出す JSON エンコーダー |

### HTTP の挙動

- `POST /mcp`: リクエストには `200 application/json`、通知と応答には `202`
- `GET` / `DELETE /mcp`: `405`（SSE ストリームもセッションも持ちません）
- `Origin` ヘッダーがあり、ローカルでも許可リストにもない場合: `403`（DNS rebinding 対策）
- 対応外の `MCP-Protocol-Version`: `400`

## サンプルと Claude Code への登録

```bash
par run --package examples/echo          # stdio: echo / add ツール
par run --package examples/http          # http://127.0.0.1:8765/mcp
```

```bash
claude mcp add par-echo -- par run --package /path/to/par-mcp/examples/echo
```

```bash
claude mcp add --transport http par-http http://127.0.0.1:8765/mcp
```

## 他の言語とつなぐ（`examples/polyglot`、`examples/runners`）

Par には FFI もプロセス起動もありませんが、HTTP と stdio は使えます。

- **gateway の後ろに並べる**: 他の言語の部分を独立した stdio の MCP サーバーとして書き、gateway の設定で Par のサーバーと並べる。クライアントには1つのツール一覧に見える。`examples/runners` が Ruby と Racket の例です。

- **Par → 他言語**: `Remote.Tool` でツールの中身を HTTP サービスに任せる。
  `examples/polyglot` では `factor` を Racket（`racket/server.rkt`, web-server）、`fib` を Haskell（`haskell/Server.hs`, warp）で実装しています。
- **他言語 → Par**: Par の MCP サーバーを子プロセスとして起動し、stdio で JSON-RPC を話す。
  `examples/polyglot/clients/racket-client.rkt` が Racket からの例です。

```bash
racket examples/polyglot/racket/server.rkt &                 # :8771
ghc -O -o fib-server examples/polyglot/haskell/Server.hs && ./fib-server &   # :8772
par run --package examples/polyglot                          # stdio の MCP サーバー
racket examples/polyglot/clients/racket-client.rkt examples/echo
```

注意:
- Par の `Http.Fetch` は本文を `Transfer-Encoding: chunked` で送ります。受け側のサーバーが chunked に対応している必要があります（warp と Racket web-server は対応、Python の `http.server` は非対応）。
- 大きな整数は文字列でやり取りしてください（Par の JSON 数値は Float です）。
- `Http.Fetch` は 10 秒間何も届かないと諦めます（接続・読み込みのタイムアウトが固定）。gateway の host API は 5 秒ごとに改行を送ってこれを避けています。
- HTTP サービスは Par とは別に起動しておく必要があります。

## OAuth で保護して公開する（`gateway/`）

`gateway/` は Go 公式 SDK で書いたゲートウェイです。Par の stdio サーバーを子プロセスとして起動し、
OAuth 2.1 のリソースサーバー（メタデータ、401/403、JWT 検証。Go から使えば `Config.Verifier` で opaque トークンなど任意の検証に差し替え可）として HTTP で公開します。
検証済みの呼び出し元は `_meta` で Par に渡るので、`Mcp.ToolWithMeta` と `Mcp.Caller` で読めます。
落ちたバックエンドは起動し直します。host API を有効にすると、Par のツールから `Host` モジュールで別のバックエンドのツールを（同じ呼び出し元として）呼んだり、名前付きの root の下のパスを安全に解決したり（`data/{sub}` のように呼び出し元ごとの root も作れるので、他のアカウントの場所に書いてしまうことを構造で防げます）、全バックエンドで共有するロックを取ったりできます（`examples/flow`）。詳しくは `gateway/README.md` を参照してください。

## テスト

```bash
cd tests && par test
```

## 既知の制限（v2 候補）

- resources / prompts / 画像コンテンツは未対応
- キャンセル（`notifications/cancelled`）は無視します
- HTTP は SSE 応答・`Mcp-Session-Id` なし
- `@core/Json` の数値は Float のみなので、2^53 を超える整数は精度が落ちます

## ライセンス

[Blue Oak Model License 1.0.0](LICENSE.md)
