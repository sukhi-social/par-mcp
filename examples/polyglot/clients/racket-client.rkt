#lang racket/base
;; Racket as an MCP client: starts a Par MCP server as a child process and
;; talks JSON-RPC over its stdin/stdout.
;;   racket clients/racket-client.rkt <par-package-dir>
(require json racket/system racket/port)

(define pkg (vector-ref (current-command-line-arguments) 0))
(define-values (proc out in err)
  (subprocess #f #f (current-error-port) (find-executable-path "par") "run" "--package" pkg))

(define (rpc! id method params)
  (write-json (hash 'jsonrpc "2.0" 'id id 'method method 'params params) in)
  (newline in) (flush-output in)
  (read-json out))

(define init (rpc! 1 "initialize" (hash 'protocolVersion "2025-11-25")))
(printf "server: ~a\n" (hash-ref (hash-ref (hash-ref init 'result) 'serverInfo) 'name))
(write-json (hash 'jsonrpc "2.0" 'method "notifications/initialized") in) (newline in)
(for ([t (hash-ref (hash-ref (rpc! 2 "tools/list" (hash)) 'result) 'tools)])
  (printf "tool: ~a\n" (hash-ref t 'name)))
(define r (rpc! 3 "tools/call" (hash 'name "echo" 'arguments (hash 'text "hello from Racket"))))
(printf "echo -> ~a\n" (hash-ref (car (hash-ref (hash-ref r 'result) 'content)) 'text))
(close-output-port in) (subprocess-wait proc)
