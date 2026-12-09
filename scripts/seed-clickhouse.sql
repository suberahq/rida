-- A small analytics database for trying Rida against ClickHouse.

CREATE TABLE rida.customers
(
    id UInt32,
    name Nullable(String),
    country LowCardinality(String),
    plan Enum8('free' = 1, 'pro' = 2, 'team' = 3) DEFAULT 'free',
    signed_up DateTime DEFAULT now()
)
ENGINE = MergeTree
ORDER BY id;

INSERT INTO rida.customers (id, name, country, plan, signed_up)
SELECT number + 1,
       if(number % 7 = 0, NULL, concat('Customer ', toString(number + 1))),
       ['EE', 'FI', 'SE', 'LV', 'DE'][number % 5 + 1],
       ['free', 'pro', 'team'][number % 3 + 1],
       now() - toIntervalDay(number % 400)
FROM numbers(2000);

CREATE TABLE rida.events
(
    id UInt64,
    customer_id UInt32,
    kind LowCardinality(String),
    amount Decimal(12, 2),
    tags Array(String),
    props Map(String, String),
    at DateTime64(3) CODEC(Delta, ZSTD),
    day Date MATERIALIZED toDate(at),
    INDEX kind_set kind TYPE set(16) GRANULARITY 4
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(at)
ORDER BY (customer_id, at)
COMMENT 'One row per thing a customer did';

CREATE TABLE rida.daily_revenue
(
    day Date,
    kind LowCardinality(String),
    revenue Decimal(18, 2),
    events UInt64
)
ENGINE = SummingMergeTree
ORDER BY (day, kind);

CREATE MATERIALIZED VIEW rida.daily_revenue_mv TO rida.daily_revenue AS
SELECT toDate(at) AS day, kind, sum(amount) AS revenue, count() AS events
FROM rida.events
GROUP BY day, kind;

INSERT INTO rida.events (id, customer_id, kind, amount, tags, props, at)
SELECT number + 1,
       number % 2000 + 1,
       ['view', 'cart', 'order', 'refund'][number % 4 + 1],
       toDecimal64((number % 997) / 10, 2),
       if(number % 3 = 0, ['mobile'], ['web', 'beta']),
       map('source', ['ads', 'search', 'mail'][number % 3 + 1]),
       now64(3) - toIntervalSecond(number * 7)
FROM numbers(1000000);

CREATE VIEW rida.orders AS
SELECT id, customer_id, amount, at FROM rida.events WHERE kind = 'order';

CREATE FUNCTION rida_with_tax AS (amount, rate) -> round(amount * (1 + rate), 2);
