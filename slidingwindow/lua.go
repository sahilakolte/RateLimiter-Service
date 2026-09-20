package slidingwindow

import (
	_ "embed"

	"github.com/redis/go-redis/v9"
)

// allowLuaSource is allow.lua, embedded at compile time. See
// tokenbucket/lua.go for why go:embed instead of reading the file at
// runtime.
//
//go:embed lua/allow.lua
var allowLuaSource string

// allowScript wraps allowLuaSource for execution. Stateless (source + its
// SHA1 only), so one package-level instance is shared by every
// RedisCounter. See tokenbucket.allowScript for how Script.Run's
// EVALSHA-then-EVAL-fallback works.
var allowScript = redis.NewScript(allowLuaSource)
