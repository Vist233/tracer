-- Take a block from a shared token bucket (budget.Shared.Take). Time is Redis's own (R-e); ARGV[5] replaces it
-- only in the test that compares this script with the Go bucket.
-- KEYS[1] bucket; ARGV: limit, window ms, need, want, [now ms]. Returns {got, wait ms}.
local now = tonumber(ARGV[5])
if not now then
  local t = redis.call('TIME')
  now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
end
local limit, per, need, want = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3]), tonumber(ARGV[4])
local rate = limit / per
local s = redis.call('HMGET', KEYS[1], 'tokens', 'at')
local tokens, at = tonumber(s[1]) or limit, tonumber(s[2]) or now
if now > at then
  tokens = math.min(limit, tokens + (now - at) * rate)
  at = now
end
local got, wait = 0, 0
if tokens >= need then
  got = math.min(want, math.floor(tokens))
  tokens = tokens - got
else
  wait = math.ceil((need - tokens) / rate)
end
redis.call('HSET', KEYS[1], 'tokens', tostring(tokens), 'at', at)
redis.call('PEXPIRE', KEYS[1], per * 2)
return {got, wait}
