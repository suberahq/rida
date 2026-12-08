-- Creates big_table with one million rows of mixed types for the spike's
-- grid and streaming measurements. Runs once, on the first start of the
-- compose database.
\set ON_ERROR_STOP on

CREATE TABLE big_table (
    id          bigint PRIMARY KEY,
    uuid        uuid        NOT NULL,
    name        text        NOT NULL,
    email       text        NOT NULL,
    amount      numeric(12, 2),
    quantity    integer     NOT NULL,
    active      boolean     NOT NULL,
    created_at  timestamptz NOT NULL,
    tags        text[],
    payload     jsonb
);

INSERT INTO big_table
SELECT
    g,
    md5(g::text)::uuid,
    'user ' || g,
    'user' || g || '@example.com',
    CASE WHEN g % 17 = 0 THEN NULL ELSE ((g::bigint * 104729) % 1000000) / 100.0 END,
    ((g::bigint * 7919) % 1000)::integer,
    g % 3 <> 0,
    timestamptz '2020-01-01' + (g * interval '37 seconds'),
    ARRAY['tag' || (g % 10), 'group' || (g % 7)],
    jsonb_build_object('n', g, 'even', g % 2 = 0, 'label', 'row ' || g)
FROM generate_series(1, 1000000) AS g;

ANALYZE big_table;
