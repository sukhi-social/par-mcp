# par-mcp-gateway

Par で書いた stdio の MCP サーバー（と、他の言語で書いた stdio の MCP サーバー）の前段に立ち、**OAuth で保護された Streamable HTTP** として公開するゲートウェイです。公式の [Go SDK](https://github.com/modelcontextprotocol/go-sdk)（v1.9.0）を使っています。

```
MCP クライアント ──HTTP(S) + Bearer──▶ par-mcp-gateway ──stdio──▶ par run（Stdio.Serve）
```

## ゲートウェイの役割

- Par サーバーを子プロセスとして起動し、`tools/list` で取得したツールをそのまま公開する。`tools/call` は stdio で Par に転送する
- OAuth 2.1 のリソースサーバーとして振る舞う
  - `/.well-known/oauth-protected-resource/mcp` で保護リソースのメタデータを返す（RFC 9728）
  - トークンがない・無効なら `401` を返し、`WWW-Authenticate` ヘッダーで `resource_metadata` と `scope` を示す
  - スコープが足りなければ `403` を返す
  - JWT は認可サーバーの JWKS で検証する。確かめる項目は署名・`iss`・`aud`（= `-resource`、RFC 8707）・`exp`
- 呼び出し元は `_meta["io.github.par-mcp/auth"] = {"sub", "scopes"}` に入れて Par に渡す。クライアントが同じキーを送ってきても上書きする。**アクセストークン自体は Par に渡さない**
- Par から届いた progress 通知を、呼び出し元のクライアントに、そのクライアント自身の progressToken で中継する（SSE）。呼び出しは並行に転送する
- JWKS の URL は、指定がなければ issuer の RFC 8414 / OIDC Discovery から自動取得する

Par 側では `Mcp.ToolWithMeta` と `Mcp.Caller(meta)` で呼び出し元を読めます（`examples/gateway-demo` の `whoami`）。

## 複数のサーバーを束ねる

runner など、Par 以外の言語（Rust、Ruby、Racket、Rhombus など）で書いた stdio の MCP サーバーも、まとめて1つのエンドポイントとして公開できます。各サーバーのツールは1つの一覧に合わさり、呼び出しはそのツールを持つサーバーに転送されます。認証済みの呼び出し元（`_meta`）と progress の中継は、どのサーバーにも同じように効きます。

```json
{
  "name": "loka",
  "servers": [
    {"name": "flows", "command": ["par", "run", "--package", "flows"]},
    {"name": "hako", "command": ["hako-mcp"], "toolPrefix": "hako_"},
    {"name": "mruby", "command": ["ruby", "mruby_runner.rb"], "toolPrefix": "mruby_"}
  ]
}
```

```bash
./par-mcp-gateway -resource https://mcp.example.com/mcp -issuer https://auth.example.com -config gateway.json
```

- 各サーバーは、設定ファイルのあるディレクトリで起動します（`"dir"` で変更可）
- ツール名が衝突すると起動時にエラーになり、両方のサーバー名を表示します。`toolPrefix` で区別してください（クライアントには `hako_run` と見え、サーバーには元の `run` で転送します）
- `name` / `version` を省くと、最初のサーバーのものを名乗ります
- サンドボックス（Landlock など）は各 runner 側の責任です。gateway は起動と転送だけを行います
- 動く例は `examples/runners/`（Ruby と Racket の最小サーバー＋ `gateway.json`）にあります

## 使い方

```bash
go build -o par-mcp-gateway ./cmd/par-mcp-gateway
./par-mcp-gateway -addr 127.0.0.1:8080 \
  -resource https://mcp.example.com/mcp \
  -issuer https://auth.example.com/realms/demo \
  -scopes mcp:tools \
  -- par run --package ../examples/gateway-demo
```

本番では TLS を終端するリバースプロキシを前に置き、`-resource` にはクライアントから見える https の URL を指定してください。

## ローカルで試す（モック認可サーバー）

`cmd/mockas` は**テスト専用**の認可サーバーです。client_credentials のみ対応で、クライアント認証はありません。

```bash
go run ./cmd/mockas -addr 127.0.0.1:9000 &
go run ./cmd/par-mcp-gateway -resource http://127.0.0.1:8080/mcp -issuer http://127.0.0.1:9000 \
  -scopes mcp:tools -- par run --package ../examples/gateway-demo &
TOKEN=$(curl -s -X POST 127.0.0.1:9000/token -d grant_type=client_credentials -d client_id=alice \
  -d resource=http://127.0.0.1:8080/mcp -d scope=mcp:tools | jq -r .access_token)
npx @modelcontextprotocol/inspector --cli http://127.0.0.1:8080/mcp --transport http \
  --header "Authorization: Bearer $TOKEN" --method tools/call --tool-name whoami
```

## テスト

```bash
go test ./...    # par が PATH にあること。モック認可サーバーと本物の Par プロセスで E2E を実行
```

検証している項目: メタデータ／トークンなし・壊れたトークン・audience 違い・期限切れ・署名の偽造 → 401、スコープ不足 → 403、正常系での tools/list と tools/call、`_meta` による成りすましの防止、長い呼び出しの最中に他の呼び出しが待たされないこと、progress がクライアントのトークンで順番どおり届くこと、Par のバックグラウンドワーカーが動き続けること、ゲートウェイを閉じると Par が SIGTERM を待たずに終了すること、Par・Ruby・Racket の3つのサーバーを束ねたときの一覧と転送、ツール名の衝突が起動時エラーになること。

## 既知の制限

- ツール一覧は起動時に1回だけ取得する（バックエンドのツールを変えたらゲートウェイを再起動する）
- バックエンドが落ちても再起動しない。そのバックエンドのツール呼び出しはエラーになる
- 結果の直前に送られた最後の progress 通知が欠けることがある（Go SDK が通知と応答を並行に処理するため。完了後の progress は送れないので捨てる）
- 転送するのは tools のみ（resources / prompts は Par 側が未対応）
- トークンイントロスペクション（不透明なトークン）は未対応。必要なら `auth.TokenVerifier` を差し替える
