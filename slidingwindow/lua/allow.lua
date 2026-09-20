-- allow.lua -- atomic sliding-window check-and-increment.
--
-- Lua-script twin of RedisCounter.Allow's Go-side logic (load -> advance
-- -> weigh -> decide -> save), moved inside Redis for the same reason
-- tokenbucket/lua/allow.lua exists: the whole read-modify-write happens
-- as one atomic step, so no other client can interleave between the read
-- and the write. Same math as Counter.advanceLocked /
-- Counter.weightedCountLocked / RedisCounter.advance /
-- RedisCounter.weightedCount, written once here.
--
-- KEYS[1] = counter key, e.g. "sw:{alice}"
--
-- ARGV[1] = limit           (max requests allowed per window)
-- ARGV[2] = window_nanos    (window length, in nanoseconds -- same unit
--                             "now"/"curr_start" are in, so the elapsed/
--                             window ratio used for the decay fraction
--                             doesn't care about unit choice)
-- ARGV[3] = now             (unix nanoseconds, supplied by the Go caller
--                             for the same reason allow.lua's ARGV[3] is:
--                             Lua has no clock worth trusting here)
-- ARGV[4] = ttl_seconds     (key TTL after this write -- two full windows
--                             of idleness, same policy as
--                             RedisCounter.save)
--
-- Note on precision: unix nanosecond timestamps (~1.7e18) exceed what an
-- IEEE-754 double (Lua 5.1's only number type) can represent exactly
-- (2^53 ~= 9e15), so curr_start/now round-trip through Lua with error on
-- the order of ~100ns. Irrelevant next to windows measured in seconds --
-- same caveat already accepted in tokenbucket/lua/allow.lua.
--
-- Returns {allowed, curr_count_after, prev_count_after, curr_start_after}:
--   allowed              1 or 0
--   curr_count_after     current-window count after this call, as a string
--   prev_count_after     previous-window count after this call, as a string
--   curr_start_after     current window's start, as a string (unix nanos)
--
-- Like the token-bucket script, the window always advances and gets
-- persisted even when the request is rejected -- a request that arrives
-- after a window boundary should still roll the window forward, whether
-- or not it itself gets a slot.

local key = KEYS[1]

local limit = tonumber(ARGV[1])
local window_nanos = tonumber(ARGV[2])
local now = tonumber(ARGV[3])
local ttl_seconds = tonumber(ARGV[4])

local epsilon = 1e-9

local data = redis.call('HMGET', key, 'curr_start', 'curr_count', 'prev_count')
local curr_start = tonumber(data[1])
local curr_count = tonumber(data[2])
local prev_count = tonumber(data[3])

-- No hash yet (first request ever seen for this key): start empty, same
-- as RedisCounter.load's zero-value case.
if curr_start == nil then
  curr_start = now
  curr_count = 0
  prev_count = 0
end

-- Advance the window forward if enough time has passed. Mirrors
-- RedisCounter.advance exactly.
local elapsed = now - curr_start
if elapsed >= 2 * window_nanos then
  prev_count = 0
  curr_count = 0
  curr_start = now
elseif elapsed >= window_nanos then
  prev_count = curr_count
  curr_count = 0
  curr_start = curr_start + window_nanos
end

-- Weighted estimate of requests within the trailing window ending now.
-- Mirrors RedisCounter.weightedCount exactly -- recomputed against the
-- (possibly just-advanced) curr_start above.
elapsed = now - curr_start
local frac = 1 - (elapsed / window_nanos)
if frac < 0 then
  frac = 0
end
local weighted = (prev_count * frac) + curr_count

local allowed = 0
if weighted + 1 <= limit + epsilon then
  curr_count = curr_count + 1
  allowed = 1
end

redis.call('HSET', key,
  'curr_start', tostring(curr_start),
  'curr_count', tostring(curr_count),
  'prev_count', tostring(prev_count))
redis.call('EXPIRE', key, ttl_seconds)

return {allowed, tostring(curr_count), tostring(prev_count), tostring(curr_start)}
