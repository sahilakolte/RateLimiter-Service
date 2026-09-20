-- allow.lua -- atomic token-bucket check-and-decrement.
--
-- This is the Lua-script twin of RedisBucket.Allow's Go-side logic
-- (load -> refill -> decide -> save), moved inside Redis so the whole
-- read-modify-write happens as one step with no other client able to
-- interleave. Same math as Bucket.refillLocked / RedisBucket.refill,
-- just written once here instead of twice (Go for tests/reference,
-- Lua for the atomic version).
--
-- KEYS[1] = bucket key, e.g. "tb:{alice}"
--
-- ARGV[1] = capacity            (max tokens the bucket can hold)
-- ARGV[2] = refill_rate         (tokens added per second)
-- ARGV[3] = now                 (unix nanoseconds, from the Go caller's
--                                 clock -- Lua has no access to a
--                                 monotonic/wall clock worth trusting
--                                 across every Redis version, so the
--                                 caller supplies "now" instead of
--                                 relying on redis.call('TIME'))
-- ARGV[4] = requested            (tokens this call wants to consume; 1
--                                 for a normal /check request)
-- ARGV[5] = ttl_seconds          (key TTL after this write, same idle-
--                                 reclaim policy as RedisBucket.idleTTL)
--
-- Returns {allowed, tokens_after, last_refill_after}:
--   allowed            1 or 0
--   tokens_after       remaining tokens, as a string (Lua's number
--                       precision doesn't survive the integer-reply
--                       path Redis uses for Lua numbers)
--   last_refill_after  the new last_refill, as a string (unix nanoseconds)
--
-- Returning the post-write state saves the Go side a second round trip
-- for Remaining()/ResetAt() right after an Allow() call, if it wants one.

local key = KEYS[1]

local capacity = tonumber(ARGV[1])
local refill_rate = tonumber(ARGV[2])
local now = tonumber(ARGV[3])
local requested = tonumber(ARGV[4])
local ttl_seconds = tonumber(ARGV[5])

local data = redis.call('HMGET', key, 'tokens', 'last_refill')
local tokens = tonumber(data[1])
local last_refill = tonumber(data[2])

-- No hash yet (first request ever seen for this key): start full, same
-- as RedisBucket.load's zero-value case.
if tokens == nil or last_refill == nil then
  tokens = capacity
  last_refill = now
end

-- Refill for time elapsed since last_refill, capped at capacity. Mirrors
-- RedisBucket.refill exactly.
local elapsed = (now - last_refill) / 1e9
if elapsed > 0 then
  tokens = tokens + (elapsed * refill_rate)
  if tokens > capacity then
    tokens = capacity
  end
  last_refill = now
end

local allowed = 0
if tokens >= requested then
  tokens = tokens - requested
  allowed = 1
end

redis.call('HSET', key, 'tokens', tostring(tokens), 'last_refill', tostring(last_refill))
redis.call('EXPIRE', key, ttl_seconds)

return {allowed, tostring(tokens), tostring(last_refill)}
