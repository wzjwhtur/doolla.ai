#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."

# URL-safe, at most 30 bytes for the Oracle Go client. All accounts expire with the fixture.
new_password() {
  openssl rand -hex 12 | sed 's/^/Aa9_/'
}
MSSQL_SA_PASSWORD=$(new_password)
MSSQL_READ_PASSWORD=$(new_password)
ORACLE_PWD=$(new_password)
ORACLE_READ_PASSWORD=$(new_password)
export MSSQL_SA_PASSWORD MSSQL_READ_PASSWORD ORACLE_PWD ORACLE_READ_PASSWORD
if [[ ${GITHUB_ACTIONS:-} == true ]]; then
  for password in "$MSSQL_SA_PASSWORD" "$MSSQL_READ_PASSWORD" "$ORACLE_PWD" "$ORACLE_READ_PASSWORD"; do
    echo "::add-mask::$password"
  done
fi

# Each run owns its Compose network, containers and volumes, including cleanup after failure.
compose=(docker compose -f .github/ci/databases/compose.yml -p "doolla-ci-${GITHUB_RUN_ID:-$$}-${GITHUB_RUN_ATTEMPT:-1}")
cli_dir=$(mktemp -d)
cleanup() {
  if [[ $? != 0 ]]; then
    "${compose[@]}" ps -a
    "${compose[@]}" logs --tail 60
  fi
  "${compose[@]}" down --volumes --remove-orphans
  rm -f "$cli_dir/doolla-db"
  rmdir "$cli_dir"
}
trap cleanup EXIT
"${compose[@]}" up -d --wait --wait-timeout 360 mssql oracle

"${compose[@]}" exec -T -e SQLCMDPASSWORD="$MSSQL_SA_PASSWORD" mssql \
  /opt/mssql-tools18/bin/sqlcmd -S localhost -U sa -C -b <<SQL
CREATE DATABASE DoollaCI;
GO
CREATE LOGIN doolla_reader WITH PASSWORD = '$MSSQL_READ_PASSWORD';
GO
USE DoollaCI;
GO
CREATE TABLE dbo.pro_mo (MoId int PRIMARY KEY, MoQty decimal(18,2) NULL);
INSERT INTO dbo.pro_mo VALUES (1, 1.25), (2, 100), (3, 0), (4, -3.5), (5, NULL), (6, 0);
CREATE USER doolla_reader FOR LOGIN doolla_reader;
GRANT SELECT ON OBJECT::dbo.pro_mo TO doolla_reader;
CREATE TABLE dbo.access_orders (ID int PRIMARY KEY, TENANT varchar(8), FACTORY varchar(8), QTY int, COST int, PHONE varchar(24));
INSERT INTO dbo.access_orders VALUES (1,'T1','SZ',6,30,'13800001234'), (2,'T1','SZ',14,70,NULL), (3,'T1','SH',10,900,'13900005678'), (4,'T2','SZ',99,5000,'13700000000'), (5,'t1','SZ',50,2000,NULL), (6,'T1','sz',60,3000,NULL);
INSERT INTO dbo.access_orders VALUES (7,'T1','MASK',0,0,'1234 ');
CREATE TABLE dbo.access_labels (ID int, TENANT varchar(8), NAME varchar(20));
INSERT INTO dbo.access_labels VALUES (1,'T1','match'), (3,'T2','foreign');
GRANT SELECT ON OBJECT::dbo.access_orders TO doolla_reader;
GRANT SELECT ON OBJECT::dbo.access_labels TO doolla_reader;
GO
SQL

# Reuse the documented Oracle schema and grants so the example itself is exercised.
{
  cat <<SQL
WHENEVER OSERROR EXIT FAILURE
WHENEVER SQLERROR EXIT FAILURE ROLLBACK
CONNECT / AS SYSDBA
ALTER SESSION SET CONTAINER=FREEPDB1;
CREATE TABLESPACE DOOLLA_FIXTURE DATAFILE '/opt/oracle/oradata/FREE/doolla_fixture.dbf' SIZE 8M AUTOEXTEND OFF;
CREATE USER DOOLLA_DEMO NO AUTHENTICATION DEFAULT TABLESPACE DOOLLA_FIXTURE QUOTA 2M ON DOOLLA_FIXTURE;
CREATE USER DOOLLA_READER IDENTIFIED BY "$ORACLE_READ_PASSWORD";
GRANT CREATE SESSION TO DOOLLA_READER;
ALTER SESSION SET CURRENT_SCHEMA=DOOLLA_DEMO;
CREATE TABLE access_orders (ID NUMBER(10), TENANT VARCHAR2(8), FACTORY VARCHAR2(8), QTY NUMBER(10), COST NUMBER(10), PHONE VARCHAR2(24));
INSERT ALL INTO access_orders VALUES (1,'T1','SZ',6,30,'13800001234') INTO access_orders VALUES (2,'T1','SZ',14,70,NULL) INTO access_orders VALUES (3,'T1','SH',10,900,'13900005678') INTO access_orders VALUES (4,'T2','SZ',99,5000,'13700000000') INTO access_orders VALUES (5,'t1','SZ',50,2000,NULL) INTO access_orders VALUES (6,'T1','sz',60,3000,NULL) SELECT 1 FROM DUAL;
INSERT INTO access_orders VALUES (7,'T1','MASK',0,0,'1234 ');
CREATE TABLE access_labels (ID NUMBER(10), TENANT VARCHAR2(8), NAME VARCHAR2(20));
INSERT ALL INTO access_labels VALUES (1,'T1','match') INTO access_labels VALUES (3,'T2','foreign') SELECT 1 FROM DUAL;
GRANT SELECT ON access_orders TO DOOLLA_READER;
GRANT SELECT ON access_labels TO DOOLLA_READER;
COMMIT;
SQL
  cat examples/trino-oracle/quantity-class.sql
  echo 'EXIT SUCCESS'
} | "${compose[@]}" exec -T oracle sqlplus -L -s /nolog

"${compose[@]}" up -d --wait --wait-timeout 180 trino
mssql_addr=$("${compose[@]}" port mssql 1433)
oracle_addr=$("${compose[@]}" port oracle 1521)
trino_addr=$("${compose[@]}" port trino 8080)
export DOOLLA_TEST_DSN_MSSQL="sqlserver://doolla_reader:${MSSQL_READ_PASSWORD}@${mssql_addr}?database=DoollaCI&encrypt=true&TrustServerCertificate=true"
export DOOLLA_TEST_DSN_ORACLE="oracle://DOOLLA_READER:${ORACLE_READ_PASSWORD}@${oracle_addr}/FREEPDB1"
export DOOLLA_TEST_DSN_TRINO="http://doolla-ci@${trino_addr}?catalog=mes&schema=dbo"
export DOOLLA_TEST_TRINO_ORACLE_MES=1
export DOOLLA_TEST_DATA_ACCESS=1
export DOOLLA_TEST_CLI_BIN="$cli_dir/doolla-db"
go -C src/doolla/integrations/database/drivers build -mod=readonly -tags 'doolla_mssql doolla_trino doolla_oracle' -o "$DOOLLA_TEST_CLI_BIN" ./cmd/doolla-db
go test -mod=readonly -count=1 -v -tags 'doolla_mssql doolla_trino doolla_oracle' \
  -run '^(TestLiveTrinoOracleMESJoin|TestLiveBackends)$/^(mssql|oracle|trino)$' ./tests/drivers
go test -mod=readonly -count=1 -v -tags 'doolla_mssql doolla_trino doolla_oracle' \
  -run '^TestLiveDataAccess' ./tests/drivers
