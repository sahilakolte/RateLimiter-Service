package tokenbucket

import (
	_ "embed"

	"github.com/redis/go-redis/v9"
)

// allowLuaSource is allow.lua, embedded at compile time so the binary
// doesn't depend on a file existing on disk at runtime (important once
// this gets containerized -- Day 25 -- and deployed -- Day 26).
//
//go:embed lua/allow.lua
var allowLuaSource string

// allowScript wraps allowLuaSource for execution. redis.Script is stateless
// (it only holds the source and its SHA1), so one package-level instance is
// shared by every RedisBucket -- there's nothing per-connection or
// per-key about it.
//
// Script.Run does the EVALSHA-first-fall-back-to-EVAL dance itself: it
// tries EVALSHA with the script's SHA1, and if Redis replies NOSCRIPT
// (script not in that server's script cache -- e.g. after a Redis
// restart, or the very first call), it retries with EVAL, which also
// re-populates the cache as a side effect. That's the same pattern
// production systems hand-roll with a redis.call('SCRIPT', 'LOAD', ...)
// step at startup; go-redis just does it lazily on first use instead.
var allowScript = redis.NewScript(allowLuaSource)
