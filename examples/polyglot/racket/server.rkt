#lang racket/base
;; POST /factor  {"n": 360}  ->  {"factors": [2,2,2,3,3,5]}
(require json web-server/servlet web-server/servlet-env racket/math)

(define (factorize n)
  (let loop ([n n] [d 2] [acc '()])
    (cond [(< n 2) (reverse acc)]
          [(> (* d d) n) (reverse (cons n acc))]
          [(zero? (remainder n d)) (loop (quotient n d) d (cons d acc))]
          [else (loop n (add1 d) acc)])))

(define (reply status v)
  (response/full status #"" (current-seconds) #"application/json" '()
                 (list (jsexpr->bytes v))))

(define (handle req)
  (with-handlers ([exn:fail? (λ (e) (reply 400 (hash 'error (exn-message e))))])
    (define n (hash-ref (bytes->jsexpr (request-post-data/raw req)) 'n))
    (unless (exact-positive-integer? n) (error "n must be a positive integer"))
    (reply 200 (hash 'factors (factorize n)))))

(serve/servlet handle #:port 8771 #:listen-ip "127.0.0.1"
               #:servlet-regexp #rx"^/factor$" #:command-line? #t)
