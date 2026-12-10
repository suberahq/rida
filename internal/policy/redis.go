package policy

import "strings"

// Redis commands, one a line as redis-cli takes them. Their names clash
// with SQL's (SET, SELECT, EXEC), so they are read only for an engine
// whose language is Redis; see ClassifyIn.

// Redis is the language name of Redis commands.
const Redis = "Redis"

// redisReads are the commands that only read.
var redisReads = setOf(
	"BROWSE", // Rida's own: reads a pattern's keys as rows
	"GET", "MGET", "GETRANGE", "STRLEN", "SUBSTR", "LCS", "EXISTS", "TYPE", "TTL", "PTTL", "EXPIRETIME", "PEXPIRETIME",
	"KEYS", "SCAN", "RANDOMKEY", "DBSIZE", "DUMP", "OBJECT", "TOUCH",
	"HGET", "HMGET", "HGETALL", "HKEYS", "HVALS", "HLEN", "HEXISTS", "HSTRLEN", "HSCAN", "HRANDFIELD",
	"LRANGE", "LLEN", "LINDEX", "LPOS",
	"SMEMBERS", "SCARD", "SISMEMBER", "SMISMEMBER", "SSCAN", "SRANDMEMBER", "SINTER", "SUNION", "SDIFF", "SINTERCARD",
	"ZRANGE", "ZRANGEBYSCORE", "ZRANGEBYLEX", "ZREVRANGE", "ZREVRANGEBYSCORE", "ZREVRANGEBYLEX", "ZSCORE", "ZMSCORE",
	"ZCARD", "ZCOUNT", "ZLEXCOUNT", "ZRANK", "ZREVRANK", "ZSCAN", "ZRANDMEMBER", "ZINTER", "ZUNION", "ZDIFF", "ZINTERCARD",
	"XRANGE", "XREVRANGE", "XLEN", "XINFO", "XPENDING", "XREAD",
	"BITCOUNT", "BITPOS", "GETBIT", "BITFIELD_RO", "PFCOUNT", "GEOPOS", "GEODIST", "GEOHASH", "GEOSEARCH", "GEORADIUS_RO", "GEORADIUSBYMEMBER_RO",
	"JSON.GET", "JSON.MGET", "JSON.TYPE", "JSON.STRLEN", "JSON.ARRLEN", "JSON.OBJKEYS", "JSON.OBJLEN", "JSON.RESP",
	"FT.SEARCH", "FT.AGGREGATE", "FT.INFO", "FT._LIST", "FT.EXPLAIN", "TS.GET", "TS.MGET", "TS.RANGE", "TS.REVRANGE", "TS.MRANGE", "TS.INFO",
	"INFO", "PING", "ECHO", "TIME", "LASTSAVE", "ROLE", "LOLWUT", "COMMAND", "MEMORY", "SLOWLOG", "LATENCY",
)

// redisWrites change keys: as a SQL verb, what they do.
var redisWrites = map[string]string{
	"SET": "UPDATE", "SETNX": "INSERT", "SETEX": "UPDATE", "PSETEX": "UPDATE", "MSET": "UPDATE", "MSETNX": "INSERT", "GETSET": "UPDATE",
	"GETDEL": "DELETE", "GETEX": "UPDATE", "APPEND": "UPDATE", "SETRANGE": "UPDATE", "INCR": "UPDATE", "DECR": "UPDATE",
	"INCRBY": "UPDATE", "DECRBY": "UPDATE", "INCRBYFLOAT": "UPDATE",
	"DEL": "DELETE", "UNLINK": "DELETE", "EXPIRE": "UPDATE", "PEXPIRE": "UPDATE", "EXPIREAT": "UPDATE", "PEXPIREAT": "UPDATE",
	"PERSIST": "UPDATE", "RENAME": "UPDATE", "RENAMENX": "UPDATE", "COPY": "INSERT", "MOVE": "UPDATE", "RESTORE": "INSERT",
	"HSET": "UPDATE", "HSETNX": "INSERT", "HMSET": "UPDATE", "HDEL": "DELETE", "HINCRBY": "UPDATE", "HINCRBYFLOAT": "UPDATE",
	"LPUSH": "INSERT", "RPUSH": "INSERT", "LPUSHX": "INSERT", "RPUSHX": "INSERT", "LPOP": "DELETE", "RPOP": "DELETE",
	"LSET": "UPDATE", "LREM": "DELETE", "LTRIM": "DELETE", "LINSERT": "INSERT", "LMOVE": "UPDATE", "RPOPLPUSH": "UPDATE",
	"SADD": "INSERT", "SREM": "DELETE", "SPOP": "DELETE", "SMOVE": "UPDATE", "SINTERSTORE": "UPDATE", "SUNIONSTORE": "UPDATE", "SDIFFSTORE": "UPDATE",
	"ZADD": "INSERT", "ZREM": "DELETE", "ZINCRBY": "UPDATE", "ZPOPMIN": "DELETE", "ZPOPMAX": "DELETE", "ZREMRANGEBYSCORE": "DELETE",
	"ZREMRANGEBYRANK": "DELETE", "ZREMRANGEBYLEX": "DELETE", "ZRANGESTORE": "UPDATE", "ZINTERSTORE": "UPDATE", "ZUNIONSTORE": "UPDATE", "ZDIFFSTORE": "UPDATE",
	"XADD": "INSERT", "XDEL": "DELETE", "XTRIM": "DELETE", "XACK": "UPDATE", "XCLAIM": "UPDATE", "XAUTOCLAIM": "UPDATE", "XGROUP": "UPDATE", "XSETID": "UPDATE",
	"SETBIT": "UPDATE", "BITFIELD": "UPDATE", "BITOP": "UPDATE", "PFADD": "INSERT", "PFMERGE": "UPDATE", "GEOADD": "INSERT", "GEOSEARCHSTORE": "UPDATE",
	"JSON.SET": "UPDATE", "JSON.DEL": "DELETE", "JSON.FORGET": "DELETE", "JSON.MSET": "UPDATE", "JSON.MERGE": "UPDATE", "JSON.ARRAPPEND": "UPDATE",
	"JSON.ARRINSERT": "UPDATE", "JSON.ARRPOP": "DELETE", "JSON.ARRTRIM": "DELETE", "JSON.NUMINCRBY": "UPDATE", "JSON.STRAPPEND": "UPDATE", "JSON.TOGGLE": "UPDATE", "JSON.CLEAR": "UPDATE",
	"TS.ADD": "INSERT", "TS.MADD": "INSERT", "TS.INCRBY": "UPDATE", "TS.DECRBY": "UPDATE", "TS.DEL": "DELETE",
}

// redisSchema change the database as a whole.
var redisSchema = setOf("FLUSHDB", "FLUSHALL", "SWAPDB", "FT.CREATE", "FT.DROPINDEX", "FT.ALTER", "TS.CREATE", "TS.ALTER", "FUNCTION", "SCRIPT")

// redisSession are commands about the connection.
var redisSession = setOf("SELECT", "AUTH", "HELLO", "CLIENT", "READONLY", "READWRITE", "RESET", "QUIT", "MULTI", "DISCARD", "WATCH", "UNWATCH")

// redisMaintenance write no keys but act on the server.
var redisMaintenance = setOf("SAVE", "BGSAVE", "BGREWRITEAOF", "CONFIG", "ACL", "SHUTDOWN", "DEBUG", "MEMORY", "SLAVEOF", "REPLICAOF", "FAILOVER", "MONITOR", "CLUSTER", "MODULE")

func setOf(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// ClassifyIn reads text in a language an engine's Info names: SQL when it
// is empty, and the languages Classify recognises by their look.
func ClassifyIn(language, text string) []Statement {
	switch language {
	case Redis:
		return classifyRedis(text)
	case GraphQL:
		return classifyGraphQL(text)
	}
	return Classify(text)
}

// classifyRedis reads one command a line; blank lines and # comments are
// skipped.
func classifyRedis(text string) []Statement {
	var out []Statement
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		out = append(out, redisCommand(line))
	}
	return out
}

func redisCommand(line string) Statement {
	words := strings.Fields(line)
	name := strings.ToUpper(strings.Trim(words[0], `"'`))
	sub := ""
	if len(words) > 1 {
		sub = strings.ToUpper(words[1])
	}
	s := Statement{Text: line, clean: line, Words: name, Kind: KindCall}
	switch {
	case redisReads[name] && !(name == "MEMORY" && sub == "PURGE") && !(name == "SLOWLOG" && sub == "RESET") && !(name == "LATENCY" && sub == "RESET"):
		s.Kind = KindRead
	case (name == "CONFIG" || name == "CLIENT" || name == "ACL" || name == "CLUSTER" || name == "FUNCTION" || name == "SCRIPT" || name == "XINFO" || name == "MODULE") &&
		(sub == "GET" || sub == "LIST" || sub == "INFO" || sub == "WHOAMI" || sub == "GETNAME" || sub == "ID" || sub == "USERS" || sub == "NODES" || sub == "SHARDS" || sub == "EXISTS" || sub == "STREAM" || sub == "GROUPS" || sub == "CONSUMERS"):
		s.Words += " " + sub
		s.Kind = KindRead
	case redisWrites[name] != "":
		s.Kind, s.Verb = KindWrite, redisWrites[name]
		// A command names the keys it changes: there is always a WHERE.
		s.Where = true
	case redisSchema[name]:
		s.Kind = KindSchema
	case redisSession[name]:
		s.Kind = KindSession
	case redisMaintenance[name]:
		s.Kind = KindMaintenance
	}
	return s
}
