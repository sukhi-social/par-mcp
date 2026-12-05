# par-mcp

English | [日本語](README.ja.md)

Write [Model Context Protocol](https://modelcontextprotocol.io/) servers in [Par](https://github.com/par-team/par-lang), and let Claude and other AI clients use your Par code as tools.

```par
def Echo = Mcp.TextTool(
  "echo", "Returns the given text unchanged.",
  Mcp.Schema(*(("text") Mcp.StringProp("Text to echo back"))),
  box [args] Json.Object(Json.Field("text", Json.String)).parse(args),
)

def Main : ! = Stdio.Serve(Mcp.Server("echo-server", "0.1.0", *(Echo)))
```

> **Status: experimental, like Par itself.** Par has no releases and no dependency versioning, so
> this library tracks Par's `main` branch. Last verified against par-lang
> [`5a96833`](https://github.com/par-team/par-lang/commit/5a96833) (2026-12-02).
> If something doesn't compile on a newer Par, please open an issue.

## Is this for you?

| You want to… | Go to |
|---|---|
| Try it in five minutes | [Quickstart](#quickstart) |
| Write your own tools | [Writing tools](#writing-tools) |
| Use it from Claude Code or Claude Desktop | [Connecting a client](#connecting-a-client) |
| Serve it over the network, with OAuth | [Choosing a transport](#choosing-a-transport) |
| Run something in the background (a clock, a long-poll, a listener) | [Background work](#background-work) |
| Reuse code written in Haskell, Racket, or another language | [Other languages](#working-with-other-languages) |
| Know what's supported before you commit | [What's supported](#whats-supported) |
| Fix something that behaves strangely | [Gotchas](#gotchas) |

## Quickstart

**1. Install Par.** There are no prebuilt binaries yet, so you build it from source. You need a Rust toolchain, and the build takes a few minutes.

```bash
git clone https://github.com/par-team/par-lang
cd par-lang && cargo install --path .
```

**2. Run the example server** and talk to it by hand. Each line on stdin is one JSON-RPC message.

```bash
git clone https://github.com/sukhi-social/par-mcp
cd par-mcp
printf '%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}' \
  '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"add","arguments":{"a":2,"b":40}}}' \
  | par run --package examples/echo
```

The second response contains `"text":"42"`.

**3. Use it from your own package.** Add the dependency to `Par.toml`, then run `par add` to fetch it:

```toml
[dependencies]
mcp = "github.com/sukhi-social/par-mcp"
```

## Writing tools

A tool has a name, a description, a JSON Schema for its arguments, and a handler.

```par
import {
  @core/Json
  @core/Try
  @mcp/JsonText
  @mcp/Mcp
}

def Add = Mcp.TextTool(
  "add", "Adds two numbers.",
  Mcp.Schema(*(("a") Mcp.NumberProp("First number"), ("b") Mcp.NumberProp("Second number"))),
  box [args] Json.Object(Json.Field("a", Json.Number)->Json.And(Json.Field("b", Json.Number)))
    .parse(args)
    ->Try.Map(box [(b) a] JsonText.Number(a + b)),
)
```

- **Parse arguments with `@core/Json` formats** (`Json.Field`, `Json.And`, `Json.OptionalField`, …). You don't need a separate validation layer.
- **Return `.err message` for errors.** The client receives a tool result with `isError: true` instead of a protocol error, so the model can read the message and retry. A missing argument produces a precise message such as `.text: missing` with no extra code.
- **Long-running calls?** Use `Mcp.StreamingTool`, whose handler returns a `Run`: any number of `.progress(message)` steps, then `.done result`. Clients that pass a `progressToken` receive each step as a `notifications/progress` message, which also tells them the call is still alive. Calls run concurrently, so one slow call never holds up the others.

  ```par
  dec Ticks : [Nat] Mcp.Run
  def Ticks = [total] Nat.Range(1, total + 1).begin.case {
    .end! => .done .ok *(.text "done"),
    .item(i) rest => Time.Sleep(Time.Second).case {
      .elapsed! => .progress(`#{i}/#{total} seconds`) rest.loop,
    },
  }
  ```

  `examples/gateway-demo` has a complete `wait` tool built this way.
- **Need to know who is calling?** Use `Mcp.ToolWithMeta`, whose handler also receives the request's `_meta`, and read the caller with `Mcp.Caller(meta)`. That information is only trustworthy behind the [gateway](#choosing-a-transport). See `examples/gateway-demo`.

## Background work

Some servers need work that runs on its own: a clock that fires on a schedule, a long-poll against another service, a listener for incoming events. Pass `Worker`s to `Stdio.ServeWith`, and share results with tools through a `@core/Cell`:

```par
dec Clock : [Cell<Nat>] Worker
def Clock = [ticks] Worker.Every(Time.Second, 0, box [n] do {
  let _ = Cell.Set(ticks, n + 1)
} in .continue {n + 1})

def Main : ! = do {
  let ticks = Cell.Cell(0)
} in Stdio.ServeWith(Mcp.Server("demo", "0.1.0", *(Ticks(ticks))), *(Clock(ticks)))
```

- `Worker.Loop(state, step)` runs `step` repeatedly. `Worker.Every(interval, state, step)` sleeps before each step. A step returns `.continue newState` or `.finish!`.
- **Shutdown is cooperative.** When stdin closes, the server finishes the requests in flight, stops each worker at the checkpoint after its current step, and exits. Keep steps short, or shutdown waits for the longest one; a long-poll should use a timeout you'd accept at shutdown.
- **Share state with tools, not notifications.** Behind the gateway, HTTP is stateless, so a message sent outside a request can't reach the client. Have the worker update a cell, and let tools read it or wait on it.

`examples/gateway-demo` runs a clock worker and exposes it through a `ticks` tool.

## Connecting a client

Claude Code:

```bash
claude mcp add par-echo -- par run --package /absolute/path/to/par-mcp/examples/echo
```

Claude Desktop (`claude_desktop_config.json`):

```json
{
  "mcpServers": {
    "par-echo": {
      "command": "par",
      "args": ["run", "--package", "/absolute/path/to/par-mcp/examples/echo"]
    }
  }
}
```

To poke at a server interactively, use [MCP Inspector](https://github.com/modelcontextprotocol/inspector):

```bash
npx @modelcontextprotocol/inspector --cli par run --package examples/echo --method tools/list
```

## Choosing a transport

| Situation | Use | Notes |
|---|---|---|
| A local client starts your server (Claude Code, Claude Desktop) | `Stdio.Serve(server)` | The simplest option, and right in most cases |
| HTTP on your own machine | `HttpTransport.Serve(server, "127.0.0.1:8080")` | Stateless Streamable HTTP at `/mcp`. Rejects non-local `Origin`s and unknown `MCP-Protocol-Version`s |
| **Anything reachable by other people** | [`gateway/`](gateway/README.md) + `Stdio.Serve` | Adds OAuth 2.1 and JWT verification. It can also front stdio servers written in other languages |

**Don't expose `HttpTransport` to the internet directly.** Par's HTTP server has no TLS and no cryptography, so it can neither terminate HTTPS nor verify a JWT signature. `gateway/` fills that gap. It is a small Go program built on the official [Go SDK](https://github.com/modelcontextprotocol/go-sdk), and it:

- runs your Par server as a child process over stdio;
- acts as an OAuth 2.1 resource server: it serves RFC 9728 metadata, answers `401` or `403` with `WWW-Authenticate`, and checks the token's signature, issuer, audience (RFC 8707), expiry, and scopes against your authorization server's JWKS;
- accepts other kinds of token, such as opaque tokens checked by introspection or a database lookup, if you plug in your own verifier (`Config.Verifier`, when used as a Go library);
- passes the verified caller to Par in `_meta`, and never forwards the token itself;
- can front several stdio servers at once, such as runners written in Rust, Ruby, or Racket, and present them as one tool list (`-config gateway.json`; see `examples/runners`);
- restarts a backend that exits, with backoff, and refreshes its tools;
- optionally lets backends call back while handling a call (the *host API*): call any other backend's tool as the same caller, resolve paths safely under named root directories (including one per caller, such as `data/{sub}`, so a wrongly built path can't reach another account's files), and take locks shared by all backends. In Par, use the `Host` module; see `examples/flow`.

```bash
cd gateway && go build -o par-mcp-gateway ./cmd/par-mcp-gateway
./par-mcp-gateway -resource https://mcp.example.com/mcp -issuer https://auth.example.com \
  -scopes mcp:tools -- par run --package ../examples/gateway-demo
```

`gateway/README.md` explains how to try it locally with the bundled test-only authorization server.

## Working with other languages

Par has no FFI and can't start processes, but it can speak HTTP and stdio. There are three ways to combine it with other languages:

- **Side by side behind the gateway.** Write the other component as its own stdio MCP server, in any language, and list it next to your Par server in the gateway's config. Clients see one combined tool list. `examples/runners` does this with Ruby and Racket. This is the simplest option when the other component is itself a tool. With the host API on, a Par tool can also call those tools itself, for example to run a flow that spans backends (`Host.CallText(meta, "ruby_run", args)`; see `examples/flow`).

The other two are demonstrated in `examples/polyglot`:

- **Par calls another language.** `Remote.Tool(name, description, schema, url)` sends the tool's arguments as JSON in a POST to `url` and returns the response body as the result. In the example, `factor` is implemented in Racket (`web-server`) and `fib` in Haskell (`warp`).
- **Another language calls Par.** Start the Par server as a child process and speak JSON-RPC over its stdin and stdout. `examples/polyglot/clients/racket-client.rkt` does this from Racket.

## What's supported

| Area | Status |
|---|---|
| Protocol versions | `2025-11-25`, `2025-06-18`, `2025-03-26` (`2026-07-28` clients still work through the gateway) |
| Lifecycle | `initialize`, `notifications/initialized`, `ping` |
| Tools | `tools/list`, `tools/call`, text content, `isError` results, progress notifications |
| Resources, prompts, image content | Not yet |
| Transports | stdio, stateless Streamable HTTP (JSON responses, no SSE or sessions). The gateway adds SSE, which streams progress |
| Authorization | Through `gateway/`: JWT via JWKS built in, or any token with a custom `Config.Verifier` (e.g. introspection), which you write in Go |
| Background work | `Worker`s run alongside stdio requests and stop cooperatively at shutdown |
| Calling other tools | Through the gateway's host API (`Host`): other backends' tools, path resolution under a root, shared locks |
| Concurrency | stdio handles requests concurrently and writes output as soon as it's ready, including while a tool waits on HTTP or a timer. `HttpTransport` is not yet verified under concurrent load. Cancellation (`notifications/cancelled`) is ignored |

## Gotchas

Things that surprised us while building this:

- **`@core/Json.Encode` writes `7` as `7.0`.** That breaks JSON-RPC ids for strictly typed clients. Use `JsonText.Encode` and `JsonText.Number` instead; this library uses them internally.
- **Large integers lose precision.** Par's JSON numbers are floats, so return big values such as IDs, money, or `fib(100)` as strings.
- **Nothing but protocol messages may go to stdout.** `Stdio.Serve` writes only responses there, so log to `Os.Stderr`. Avoid `Console.print` in a stdio server, because it writes to stdout and doesn't flush.
- **`Http.Fetch` sends request bodies with `Transfer-Encoding: chunked`.** The server behind `Remote.Tool` must accept chunked bodies. Warp and Racket's `web-server` do; Python's `http.server` does not.
- **Par evaluates concurrently, so `let` doesn't wait.** In `let state = step(state)` followed by another action, that action can run before `step` finishes. To sequence, match on the result: `step(state).case { ... }` runs its branches only once the result exists.
- **An effect with only constant arguments can run just once.** In a function body, `Time.Sleep(Time.Second)` may be evaluated once and shared by every call, so only the first call sleeps. Make the effect depend on an argument, or put it in a loop body. `Worker.Every` does the latter.
- **Through the gateway, the last progress notification can be dropped.** The Go SDK processes notifications concurrently with responses, so a progress message sent just before the result can arrive after the call has completed. It is then discarded, since progress must not follow completion. Earlier messages arrive in order.
- **`Http.Fetch` gives up after 10 seconds without a byte.** Par's HTTP client has fixed connect and read timeouts. The gateway's host API works around this for slow tools by sending a newline every 5 seconds; other endpoints you call from Par need to answer, or start streaming, within 10 seconds.
- **Dependencies always track `main`.** `par add` fetches the latest commit with no pinning, so expect occasional breakage.

## API

| Module | Name | Purpose |
|---|---|---|
| `Mcp` | `Server`, `ServerWithInstructions` | Define a server |
| | `TextTool`, `Tool`, `ToolWithMeta`, `StreamingTool` | Define tools (text result / content list / with `_meta` / with progress) |
| | `Run` | A running call: `.progress(message)` steps, then `.done result` |
| | `Schema`, `StringProp`, `NumberProp`, `Obj` | Build JSON Schemas and JSON objects |
| | `Caller`, `CallerKey` | Read the caller the gateway put in `_meta` |
| | `Handle`, `HandleText` | Transport-independent, pure dispatcher (one message in, optional response out) |
| | `Messages`, `HandleLine` | Like `Handle`, but return every outgoing message (progress, then the response), produced incrementally |
| `Stdio` | `Serve`, `ServeWith` | Serve over stdin and stdout, optionally with background workers |
| `Worker` | `Loop`, `Every`, `Step` | Background work that stops cooperatively |
| `HttpTransport` | `Serve`, `ServeWithOrigins` | Serve over stateless Streamable HTTP |
| `Remote` | `Tool`, `PostJson` | Tools implemented behind an HTTP endpoint |
| `Host` | `Call`, `CallText`, `ResolvePath`, `Lock`, `Unlock` | Call back into the gateway while handling a call (host API) |
| `JsonText` | `Encode`, `Number` | JSON encoding that keeps integers as integers |

Run `par doc` inside a package that depends on par-mcp to browse the full documentation.

## Repository layout

```
src/        the Par library (Mcp, Stdio, Worker, HttpTransport, Remote, Host, JsonText)
tests/      par test suite for the library
examples/   echo, http, polyglot (Racket + Haskell), gateway-demo, runners (Ruby + Racket behind the gateway),
            flow (Par calling a Ruby tool, locks and paths through the host API)
gateway/    OAuth gateway in Go, with end-to-end tests
```

## Testing

```bash
cd tests && par test        # library tests
cd gateway && go test ./... # gateway end-to-end tests (needs `par` on PATH)
```

## License

[Blue Oak Model License 1.0.0](LICENSE.md)
