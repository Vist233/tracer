-- Take a concurrency slot (budget.Shared.Acquire). A slot is the request id scored by its own deadline, so it
-- ends without anybody (R-b); taking it again for the same id is harmless (R-a). Time is Redis's own (R-e).
-- KEYS[1] slots; ARGV: id, limit, ttl ms. Returns 1 when held.
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local ttl = tonumber(ARGV[3])
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
if redis.call('ZSCORE', KEYS[1], ARGV[1]) then
  return 1
end
if redis.call('ZCARD', KEYS[1]) >= tonumber(ARGV[2]) then
  return 0
end
redis.call('ZADD', KEYS[1], now + ttl, ARGV[1])
if redis.call('PTTL', KEYS[1]) < ttl then
  redis.call('PEXPIRE', KEYS[1], ttl)
end
return 1
