#!/bin/bash
# 01-schema.sql creates nginx.logs. When CLICKHOUSE_DATABASE / CLICKHOUSE_TABLE
# name another table, create it with the same structure. Like every file here,
# this runs on the FIRST start only (empty data volume).
db="${CLICKHOUSE_DATABASE:-nginx}"
table="${CLICKHOUSE_TABLE:-logs}"
if [ "$db.$table" != "nginx.logs" ]; then
    clickhouse-client --user "${CLICKHOUSE_USER:-default}" --password "${CLICKHOUSE_PASSWORD:-}" --multiquery --query "
        CREATE DATABASE IF NOT EXISTS \`$db\`;
        CREATE TABLE IF NOT EXISTS \`$db\`.\`$table\` AS nginx.logs;"
fi
