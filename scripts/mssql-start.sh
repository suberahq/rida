#!/bin/bash
# Starts SQL Server and, the first time, seeds it with seed-mssql.sql.
# Development only.
set -e
/opt/mssql/bin/sqlservr &
pid=$!
sqlcmd() { /opt/mssql-tools18/bin/sqlcmd -C -S localhost -U sa -P "$MSSQL_SA_PASSWORD" "$@"; }
for _ in $(seq 120); do
  sqlcmd -Q "SELECT 1" -b > /dev/null 2>&1 && break
  sleep 1
done
if [ "$(sqlcmd -h -1 -W -Q "SET NOCOUNT ON; SELECT count(*) FROM sys.databases WHERE name = 'rida'")" = "0" ]; then
  sqlcmd -b -i /seed/seed-mssql.sql
fi
wait $pid
