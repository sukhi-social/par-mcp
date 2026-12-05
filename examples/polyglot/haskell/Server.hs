{-# LANGUAGE OverloadedStrings #-}
-- POST /fib  {"n": 100}  ->  {"fib": "354224848179261915075"}
-- The result is a string: Par's Json numbers are Floats and would lose precision.
import Data.Aeson
import qualified Data.Aeson.KeyMap as KM
import Network.HTTP.Types
import Network.Wai
import Network.Wai.Handler.Warp

fib :: Int -> Integer
fib n = fst (go n) where
  go 0 = (0, 1)
  go k = let (a, b) = go (k `div` 2)
             c = a * (2 * b - a)
             d = a * a + b * b
         in if even k then (c, d) else (d, c + d)

app :: Application
app req respond = do
  body <- strictRequestBody req          -- warp decodes chunked bodies
  respond $ case (requestMethod req, pathInfo req, decode body) of
    ("POST", ["fib"], Just (Object o))
      | Just (Number x) <- KM.lookup "n" o, x >= 0, x <= 100000
      , x == fromInteger (truncate x) ->
          json status200 (object ["fib" .= show (fib (truncate x))])
    _ -> json status400 (object ["error" .= ("expected POST /fib {\"n\": integer 0..100000}" :: String)])
  where json s v = responseLBS s [(hContentType, "application/json")] (encode v)

main :: IO ()
main = runSettings (setHost "127.0.0.1" (setPort 8772 defaultSettings)) app
