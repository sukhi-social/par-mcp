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

## JWT 以外のトークン（ライブラリとして使う場合）

opaque トークン（例: `a_...`）をトークンイントロスペクション（RFC 7662）や DB 照会で確かめたいときは、Go から `gateway.New` を呼び、`Config.Verifier` に検証関数を渡します。指定すると組み込みの JWT 検証は使われず、JWKS も取りに行かず、`Issuer` も必須でなくなります。

```go
g, err := gateway.New(ctx, gateway.Config{
	Backends: backends,
	Resource: "https://mcp.example.com/mcp",
	Issuer:   "https://auth.example.com", // 任意。メタデータの authorization_servers に載る
	Scopes:   []string{"mcp:tools"},
	Verifier: func(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
		acct, ok := lookup(ctx, token) // 自前の照会
		if !ok {
			return nil, fmt.Errorf("unknown token: %w", auth.ErrInvalidToken) // → 401
		}
		return &auth.TokenInfo{UserID: acct.ID, Scopes: acct.Scopes, Expiration: acct.Expiry}, nil
	},
})
```

- 返した `UserID` と `Scopes` が `_meta` の呼び出し元になり、`Scopes` は `Config.Scopes` と照らして足りなければ `403` になる
- 無効なトークンには `auth.ErrInvalidToken` を包んだエラーを返す。それ以外のエラーは `500` になる
- **audience の確認は Verifier の責任**。そのトークンがこのリソース向けに発行されたものかを確かめること
- `Expiration` がゼロのトークンは既定で拒否する。有効期限を Verifier 側で管理するなら `AllowMissingExpiration: true` にする
- `Issuer` を省くとメタデータに `authorization_servers` が載らないため、MCP クライアントは認可サーバーを自動では見つけられない。トークンを別の経路で配る場合向け
- コマンド（`par-mcp-gateway`）は今のところ JWT のみ対応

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

### 落ちたバックエンドの立て直し

バックエンドのプロセスが終了すると、ゲートウェイが起動し直します。

- 待ち時間は 0.1 秒から始まり、起動後 10 秒以内にまた落ちるたびに倍になります（上限 30 秒）。10 秒以上動いてから落ちた場合は 0.1 秒に戻ります
- 起動し直したらツール一覧を取り直し、増えたツールは追加、消えたツールは削除します。クライアントには次の `tools/list` で反映されます
- 落ちた瞬間に実行中だった呼び出しはエラーになります。起動し直している間の呼び出しは、すぐに `isError: true`（「restarting」）で返ります
- 他のバックエンドには影響しません

## host API（バックエンドからゲートウェイを呼ぶ）

`"hostApi": true`（Go では `Config.HostAPI`）にすると、バックエンドはツール呼び出しを処理している間、ゲートウェイを呼び返せます。Par の flow から、Rust や Ruby で書いた別のバックエンドのツールを呼ぶための仕組みです。

```json
{
  "servers": [
    {"name": "flow", "command": ["par", "run", "--package", "."]},
    {"name": "ruby", "command": ["ruby", "../runners/server.rb"], "toolPrefix": "ruby_"}
  ],
  "hostApi": true,
  "roots": {"default": "data/{sub}", "shared": "data/shared"}
}
```

転送される各呼び出しの `_meta["io.github.par-mcp/host"]` に `{"url", "token"}` が入ります。`url` はループバック上のステートレスな Streamable HTTP の MCP エンドポイント（応答は JSON）、`token` はその呼び出しが終わるまでだけ有効な bearer トークンです。そこに `tools/call` を送ると、次のものが呼べます。

| ツール | 内容 |
|---|---|
| どのバックエンドのツールでも（クライアントに見える名前で） | **同じ呼び出し元として**呼ぶ。呼ばれた側の `_meta` にも同じ caller が入る |
| `host.resolve_path` `{"path", "root"?}` | 名前付き root（省略時は `"default"`）の下の相対パスを絶対パスにする。`..` やシンボリックリンクで root の外に出るパスは拒否する（root が1つもなければ無効） |
| `host.lock` `{"name", "waitSeconds"?}` | 名前付きロックを取り、lease を返す。全バックエンドで共有。既定で 30 秒まで待つ |
| `host.unlock` `{"lease"}` | lease を返す。返し忘れても、ロックを取った呼び出しが終わった時点で解放する |

Par からは `Host` モジュールで使えます（`examples/flow`）。

```par
def Count = Mcp.ToolWithMeta("count", "...", schema, box [meta, args] catch e => .err e in do {
  let try name = Json.Object(Json.Field("name", Json.String)).parse(args)
  let try lease = Host.Lock(meta, `counter:${name}`)
  let try file = Host.ResolvePath(meta, `${name}.count`)
  let try n = ReadCount(file)
  let try _ = Os.WriteFile(Os.Path(file), `#{n + 1}`)
  let try _ = Host.Unlock(meta, lease)
} in .ok *(.text `#{n + 1}`))
```

各手順は `let try` で前の結果に一致させてから進むので、「ロック → 読む → 書く → 解放」の順番が保たれます。`Host.CallText(meta, "ruby_run", args)` で別のバックエンドのツールを呼べます。

### root（呼び出し元ごとの場所と共有の場所）

`"roots"`（Go では `Config.Roots`）は、名前から場所への対応です。場所に `{sub}` を含めると、**呼び出し元ごとの root** になります。

- `"data/{sub}"` は、alice の呼び出しでは `data/alice`、bob の呼び出しでは `data/bob` になる。`{sub}` は検証済みの呼び出し元（トークンの subject）で、host API の入れ子の呼び出しでも引き継がれる。バックエンドが選ぶことはできない
- その root からは、他の呼び出し元のディレクトリには届かない（`../bob/...` は「root の外」として拒否する）。Par 側でパスの組み立てを間違えても、他人の場所には書けない
- 呼び出し元のディレクトリは、初めて使うときに 0700 で作る。`{sub}` より前の部分は起動時に存在している必要がある
- 呼び出し元のディレクトリやその下がシンボリックリンクで外を指していたら拒否する
- subject が空、`.`、`..`、または `/` `\` NUL を含む場合は拒否する
- `{sub}` はパスの1区切り全体として書く（`data/{sub}/home` は可、`data/u-{sub}` は不可）
- `{sub}` のない root（上の `"shared"` など）は全員で共有する。チームや共有ドライブ用
- `"root": "dir"` は `"roots": {"default": "dir"}` の省略形

Par からは、`Host.ResolvePath(meta, path)` で default の root を、`Host.ResolvePathIn(meta, "shared", path)` で名前を指定して使います。

- トークンは呼び出しごとに新しく作り、その呼び出しが返ると無効になる。バックエンドが呼び出し元を偽ることはできない
- 入れ子は `MaxCallDepth`（8 段）まで。循環してもそこで止まる
- 時間のかかる呼び出しには、5 秒ごとに改行を送って接続を保つ（Par の `Http.Fetch` は 10 秒間何も届かないと諦めるため）。その場合 HTTP ステータスは常に 200 で、エラーは JSON-RPC の本文で返る
- 自分がすでに持っているロックを取ろうとすると、自分を待つことになる（再入不可）
- `host.resolve_path` の確認と、その後のファイル操作の間にシンボリックリンクが作られることは防げない。信頼できないコード（AI が走らせる job など）に root の下へ直接書かせず、結果を普通のファイルとして持ち帰らせる形にすると、この隙はなくなる
- host API 経由の呼び出しでは progress は中継しない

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

検証している項目（host API と立て直し）: Par のツールから Ruby のツールを同じ呼び出し元として呼べること、同じ Par プロセスのツールも呼べること、入れ子の上限、8 並列の read-modify-write がロックで失われないこと、root の外に出るパスの拒否、呼び出し元ごとの root で alice と bob の場所が分かれ共有の root は共有されること、`{sub}` に使えない subject やシンボリックリンクで他人の場所を指す root の拒否、12 秒かかる呼び出しが Par の 10 秒タイムアウトを越えて返ること、呼び出しが終わるとトークンと lease が無効になること、落ちたバックエンドが起動し直してツール一覧が更新されること、実行中の呼び出しがあっても `Close` がすぐ終わること。

検証している項目（認可と転送）: メタデータ／トークンなし・壊れたトークン・audience 違い・期限切れ・署名の偽造 → 401、スコープ不足 → 403、正常系での tools/list と tools/call、`_meta` による成りすましの防止、長い呼び出しの最中に他の呼び出しが待たされないこと、progress がクライアントのトークンで順番どおり届くこと、Par のバックグラウンドワーカーが動き続けること、ゲートウェイを閉じると Par が SIGTERM を待たずに終了すること、Par・Ruby・Racket の3つのサーバーを束ねたときの一覧と転送、ツール名の衝突が起動時エラーになること。

## 既知の制限

- ツール一覧は起動時と、バックエンドを起動し直したときに取得する（動いているバックエンドの `list_changed` 通知には追従しない）
- 結果の直前に送られた最後の progress 通知が欠けることがある（Go SDK が通知と応答を並行に処理するため。完了後の progress は送れないので捨てる）
- 転送するのは tools のみ（resources / prompts は Par 側が未対応）
- トークンイントロスペクションは組み込みでは持たない。`Config.Verifier` で差し替える
- キャンセルは中継しない（クライアントの `notifications/cancelled` はバックエンドに届かない）
