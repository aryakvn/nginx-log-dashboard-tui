-- =============================================================================
-- nginx-log-analytics: ClickHouse schema
-- Mounted automatically into the ClickHouse container on first start
-- (/docker-entrypoint-initdb.d). Safe to re-run manually with
--   docker compose exec clickhouse clickhouse-client < clickhouse/init/01-schema.sql
-- =============================================================================

CREATE DATABASE IF NOT EXISTS nginx;

CREATE TABLE IF NOT EXISTS nginx.logs
(
    ts              DateTime64(3, 'UTC')  -- request end time, UTC
    , client_ip     String                -- real visitor (first public XFF entry, else first valid one, else remote_addr)
    , cdn_ip        String                -- address nginx saw the connection from (CDN edge / LB)
    , country       LowCardinality(String) -- ISO-3166 alpha-2, '' or '--' when unknown (offline GeoIP)
    , method        LowCardinality(String)
    , path          String
    , protocol      LowCardinality(String)
    , status        UInt16
    , bytes         UInt64                -- body_bytes_sent
    , request_length UInt64
    , request_time  Float32               -- nginx total request handling time, seconds
    , upstream_time Float32               -- slowest upstream_response_time hop, 0 = served directly
    , upstream_connect Float32            -- slowest upstream_connect_time hop
    , cache_status  LowCardinality(String) -- HIT / MISS / EXPIRED / BYPASS / '' 
    , referer       String
    , user_agent    String
    , host          String                -- HTTP Host header
    , server_name   LowCardinality(String)
    , scheme        LowCardinality(String)
    , inserted_at   DateTime64(3, 'UTC') MATERIALIZED now64(3)
)
ENGINE = MergeTree
PARTITION BY toYYYYMMDD(ts)
ORDER BY (ts, client_ip)
-- non_replicated_deduplication_window: a retried INSERT whose first attempt
-- actually succeeded (e.g. timeout on the response) is dropped as a duplicate
-- instead of doubling rows. The collector identifies each batch by an
-- insert_deduplication_token (inserted_at differs per attempt, so the data
-- itself never matches). Existing deployments:
--   ALTER TABLE nginx.logs MODIFY SETTING non_replicated_deduplication_window = 100;
-- request_length was UInt32, which wraps silently at 4 GiB (a 5 GiB upload is
-- stored as 1 GiB). Existing deployments:
--   ALTER TABLE nginx.logs MODIFY COLUMN request_length UInt64;
SETTINGS index_granularity = 8192, non_replicated_deduplication_window = 100;

-- Retention: FOREVER by default (user choice).
-- To add retention later (e.g. keep 2 years), run once:
--   ALTER TABLE nginx.logs MODIFY TTL ts + INTERVAL 2 YEAR;
-- To roll back to forever:
--   ALTER TABLE nginx.logs REMOVE TTL;

-- Handy projection-free indexes for admin-style point queries (cheap, optional):
--   ALTER TABLE nginx.logs ADD INDEX idx_status status TYPE minmax GRANULARITY 2;
--   ALTER TABLE nginx.logs ADD INDEX idx_client client_ip TYPE bloom_filter GRANULARITY 4;
