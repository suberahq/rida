#!/bin/sh
# Seeds the local Weaviate with authors and articles, and notes kept per
# tenant, once. Development only: run by `make db-weaviate-up` in a
# container with curl.
set -e
W=${WEAVIATE:-http://weaviate:8080}
auth="Authorization: Bearer rida"
post() { curl -sf -H "$auth" -H 'Content-Type: application/json' -X POST "$W$1" -d @- > /dev/null; }

# Notes, in a collection with tenants: acme and globex are active,
# initech is cold and cannot be read.
if ! curl -sf -H "$auth" "$W/v1/schema/Note" > /dev/null; then
  post /v1/schema <<'JSON'
{"class": "Note", "description": "Notes, kept apart per customer", "vectorizer": "none",
 "multiTenancyConfig": {"enabled": true},
 "properties": [
  {"name": "text", "dataType": ["text"]},
  {"name": "pinned", "dataType": ["boolean"]}]}
JSON
  post /v1/schema/Note/tenants <<'JSON'
[{"name": "acme"}, {"name": "globex"}, {"name": "initech", "activityStatus": "COLD"}]
JSON
  awk 'BEGIN {
    printf "{\"objects\": ["
    for (i = 1; i <= 30; i++) {
      tenant = (i <= 20 ? "acme" : "globex")
      printf "%s{\"class\": \"Note\", \"tenant\": \"%s\", \"id\": \"00000000-0000-4000-8000-b%011d\", \"properties\": {\"text\": \"Note %d for %s\", \"pinned\": %s}, \"vector\": [%f, %f]}", (i > 1 ? "," : ""), tenant, i, i, tenant, (i % 4 == 0 ? "true" : "false"), sin(i), cos(i)
    }
    printf "]}"
  }' | post /v1/batch/objects
  echo "seeded notes"
fi

if curl -sf -H "$auth" "$W/v1/schema/Article" > /dev/null; then
  echo "already seeded"
  exit 0
fi

post /v1/schema <<'JSON'
{"class": "Author", "description": "People who write articles", "vectorizer": "none",
 "properties": [
  {"name": "name", "dataType": ["text"]},
  {"name": "country", "dataType": ["text"], "tokenization": "field"}]}
JSON
post /v1/schema <<'JSON'
{"class": "Article", "description": "Articles of a small magazine", "vectorizer": "none",
 "vectorIndexConfig": {"distance": "cosine"},
 "invertedIndexConfig": {"indexNullState": true, "indexTimestamps": true},
 "properties": [
  {"name": "title", "dataType": ["text"]},
  {"name": "body", "dataType": ["text"], "indexFilterable": false},
  {"name": "published", "dataType": ["date"]},
  {"name": "words", "dataType": ["int"]},
  {"name": "rating", "dataType": ["number"]},
  {"name": "tags", "dataType": ["text[]"], "tokenization": "field"},
  {"name": "featured", "dataType": ["boolean"]},
  {"name": "writtenBy", "dataType": ["Author"]}]}
JSON

awk 'BEGIN {
  split("Ann Tamm|Bo Lind|Cy Park|Dee Kask|Eli Rebane", names, "|")
  split("EE|SE|KR|EE|FI", countries, "|")
  printf "{\"objects\": ["
  for (i = 1; i <= 5; i++) {
    printf "%s{\"class\": \"Author\", \"id\": \"00000000-0000-4000-8000-a%011d\", \"properties\": {\"name\": \"%s\", \"country\": \"%s\"}, \"vector\": [%f, %f, %f, %f]}", (i > 1 ? "," : ""), i, names[i], countries[i], sin(i), cos(i), sin(2*i), cos(2*i)
  }
  printf "]}"
}' | post /v1/batch/objects

awk 'BEGIN {
  split("wolves|forests|the sea|old towns|winter|saunas|bogs|islands", topics, "|")
  split("nature|travel|food|history|science", tags, "|")
  printf "{\"objects\": ["
  for (i = 1; i <= 300; i++) {
    t = topics[i % 8 + 1]; a = i % 5 + 1
    day = 1 + i % 28; month = 1 + int(i / 28) % 12
    printf "%s{\"class\": \"Article\", \"id\": \"00000000-0000-4000-8000-%012d\", \"properties\": {", (i > 1 ? "," : ""), i
    printf "\"title\": \"On %s, part %d\", \"body\": \"A long read about %s, the %dth of its kind.\", ", t, i, t, i
    printf "\"published\": \"2026-%02d-%02dT10:00:00Z\", \"words\": %d, \"rating\": %.1f, ", month, day, 400 + (i * 37) % 3000, 1 + (i * 7) % 40 / 10
    printf "\"tags\": [\"%s\", \"%s\"], \"featured\": %s", tags[i % 5 + 1], tags[(i + 2) % 5 + 1], (i % 9 == 0 ? "true" : "false")
    printf ", \"writtenBy\": [{\"beacon\": \"weaviate://localhost/Author/00000000-0000-4000-8000-a%011d\"}]", a
    printf "}, \"vector\": [%f, %f, %f, %f]}", sin(i % 8), cos(i % 8), sin(i / 50), cos(i / 50)
  }
  printf "]}"
}' | post /v1/batch/objects
echo seeded
