//go:build doolla_mssql && doolla_trino

package drivers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	doolla "doolla.ai/sdk"
	"doolla.ai/sdk/integrations/database"
)

func TestLiveTrinoOracleMESJoin(t *testing.T) {
	if os.Getenv("DOOLLA_TEST_TRINO_ORACLE_MES") != "1" {
		t.Skip("requires the Oracle quantity-class fixture and the MES database")
	}
	mssqlDSN, trinoDSN := os.Getenv("DOOLLA_TEST_DSN_MSSQL"), os.Getenv("DOOLLA_TEST_DSN_TRINO")
	if mssqlDSN == "" || trinoDSN == "" {
		t.Fatal("set DOOLLA_TEST_DSN_MSSQL and DOOLLA_TEST_DSN_TRINO")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	mes, err := database.Open("mssql", mssqlDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer mes.Close()

	// Read an independent baseline directly from SQL Server, including NULL quantities.
	var positive, zero, negative, unknown int64
	err = mes.QueryRowContext(ctx, `SELECT
		COUNT_BIG(CASE WHEN MoQty > 0 THEN 1 END), COUNT_BIG(CASE WHEN MoQty = 0 THEN 1 END),
		COUNT_BIG(CASE WHEN MoQty < 0 THEN 1 END), COUNT_BIG(CASE WHEN MoQty IS NULL THEN 1 END)
		FROM dbo.pro_mo`).Scan(&positive, &zero, &negative, &unknown)
	if err != nil {
		t.Fatal(err)
	}
	var want []map[string]any
	for _, bucket := range []struct {
		code, name string
		count      int64
	}{{"N", "NEGATIVE", negative}, {"P", "POSITIVE", positive}, {"U", "UNKNOWN", unknown}, {"Z", "ZERO", zero}} {
		if bucket.count > 0 {
			want = append(want, map[string]any{"class_code": bucket.code, "class_name": bucket.name, "order_count": fmt.Sprint(bucket.count)})
		}
	}
	if len(want) == 0 {
		t.Fatal("cross-source acceptance needs at least one MES order")
	}

	trino, err := database.Open("trino", trinoDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer trino.Close()
	query, err := os.ReadFile("../../examples/trino-oracle/cross-source.sql")
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(map[string]string{"sql": string(query)})
	if err != nil {
		t.Fatal(err)
	}
	result, err := (doolla.SQLTool{DB: trino, DisableArtifacts: true}).Run(ctx, doolla.User{ID: "live-test"}, args)
	if err != nil {
		t.Fatal(err)
	}
	rows, ok := result.Metadata["results"].([]map[string]any)
	if !ok {
		t.Fatalf("expected SQL rows, got %T", result.Metadata["results"])
	}
	for _, row := range rows {
		row["order_count"] = fmt.Sprint(row["order_count"])
	}
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("cross-source rows = %v, want %v from MES counts and Oracle fixture", rows, want)
	}
}
