#!/bin/sh
# Seeds the dev Redis with a small shop's keys, once: customers and
# orders as hashes, sessions as JSON strings, products as JSON documents,
# tags as sets, a leaderboard, a queue and a stream of events.
set -eu
cli() { redis-cli -h redis --user rida --pass rida --no-auth-warning "$@"; }
if [ "$(cli EXISTS seeded)" = "1" ]; then
  echo "Redis is seeded already."
  exit 0
fi
awk 'BEGIN {
  split("EE FI SE NO DE", countries, " ")
  split("pending paid shipped cancelled", statuses, " ")
  for (i = 1; i <= 200; i++) {
    printf "HSET customer:%d name \"Customer %d\" email customer%d@example.com country %s created_at 2026-%02d-%02dT09:00:00Z\n", i, i, i, countries[i % 5 + 1], i % 12 + 1, i % 28 + 1
    if (i % 4 == 0) printf "SADD customer:%d:tags vip newsletter\n", i
    else if (i % 3 == 0) printf "SADD customer:%d:tags newsletter\n", i
  }
  for (i = 1; i <= 2000; i++) {
    printf "HSET order:%d customer_id %d status %s total %d.%02d items %d at 2026-%02d-%02dT%02d:00:00Z\n", i, i % 200 + 1, statuses[i % 4 + 1], (i * 37) % 500 + 5, i % 100, i % 5 + 1, i % 12 + 1, i % 28 + 1, i % 24
  }
  for (i = 1; i <= 20; i++) {
    printf "JSON.SET product:%d $ \"{\\\"sku\\\":\\\"SKU-%03d\\\",\\\"name\\\":\\\"Product %d\\\",\\\"price\\\":%d.99,\\\"stock\\\":%d,\\\"tags\\\":[\\\"shop\\\",\\\"p%d\\\"]}\"\n", i, i, i, i * 3, i * 7 % 40, i % 3
  }
  for (i = 1; i <= 50; i++) {
    printf "SET session:%08x%08x \"{\\\"customer_id\\\":%d,\\\"ip\\\":\\\"10.0.0.%d\\\",\\\"agent\\\":\\\"Firefox\\\"}\" EX 86400\n", i * 2654435761 % 4294967296, i * 40503, i, i
    printf "ZADD leaderboard %d customer:%d\n", (i * 7919) % 1000, i
  }
  for (i = 1; i <= 30; i++) printf "RPUSH queue:emails \"welcome customer%d@example.com\"\n", i
  for (i = 1; i <= 100; i++) printf "XADD events * type %s customer_id %d\n", (i % 3 == 0 ? "order" : "signup"), i
  print "SET stats:visits 12345"
  print "SET stats:signups 200"
  print "HSET config currency EUR tax_rate 0.22 maintenance false"
  print "SET seeded 1"
}' | cli > /dev/null
echo "Seeded Redis: $(cli DBSIZE) keys."
