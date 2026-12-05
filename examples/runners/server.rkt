#lang racket/base
;; A minimal stdio MCP server in Racket, standing in for a runner.
;; Tool "run": prime factorization of a positive integer.
(require json racket/port)

(define (send! v) (write-json v) (newline) (flush-output))
(define (reply id result) (send! (hasheq 'jsonrpc "2.0" 'id id 'result result)))
(define (fail id code msg)
  (send! (hasheq 'jsonrpc "2.0" 'id id 'error (hasheq 'code code 'message msg))))
(define (text-result s [error? #f])
  (hasheq 'content (list (hasheq 'type "text" 'text s)) 'isError error?))

(define (factorize n)
  (let loop ([n n] [d 2] [acc '()])
    (cond [(< n 2) (reverse acc)]
          [(> (* d d) n) (reverse (cons n acc))]
          [(zero? (remainder n d)) (loop (quotient n d) d (cons d acc))]
          [else (loop n (add1 d) acc)])))

(define tools
  (list (hasheq 'name "run"
                'description "Prime factorization of a positive integer (implemented in Racket)."
                'inputSchema (hasheq 'type "object"
                                     'properties (hasheq 'n (hasheq 'type "integer"))
                                     'required (list "n")))))

(for ([line (in-lines)] #:unless (regexp-match? #px"^\\s*$" line))
  (define msg (with-handlers ([exn:fail? (λ (_) #f)]) (string->jsexpr line)))
  (define id (and (hash? msg) (hash-ref msg 'id #f)))
  (define params (if (hash? msg) (hash-ref msg 'params (hasheq)) (hasheq)))
  (cond
    [(not msg) (fail (json-null) -32700 "Parse error")]
    [(not id) (void)] ; notification
    [else
     (case (hash-ref msg 'method #f)
       [("initialize")
        (reply id (hasheq 'protocolVersion (hash-ref params 'protocolVersion "2025-11-25")
                          'capabilities (hasheq 'tools (hasheq))
                          'serverInfo (hasheq 'name "racket-runner" 'version "0.1.0")))]
       [("ping") (reply id (hasheq))]
       [("tools/list") (reply id (hasheq 'tools tools))]
       [("tools/call")
        (define n (hash-ref (hash-ref params 'arguments (hasheq)) 'n #f))
        (cond [(not (equal? (hash-ref params 'name #f) "run")) (fail id -32602 "Unknown tool")]
              [(exact-positive-integer? n)
               (reply id (text-result (format "~a = ~a" n (factorize n))))]
              [else (reply id (text-result "n must be a positive integer" #t))])]
       [else (fail id -32601 "Method not found")])]))
