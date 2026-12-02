//go:build doolla_trino

package drivers

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"

	"github.com/trinodb/trino-go-client/trino"
)

// Trino's statement endpoint accepts one SQL statement without a client-side
// terminator. Keep the native connector's pooling, ping and cancellation.
func init() { sql.Register("doolla-trino", trinoDriver{}) }

type trinoDriver struct{}

func (d trinoDriver) Open(dsn string) (driver.Conn, error) {
	connector, err := d.OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	return connector.Connect(context.Background())
}

func (trinoDriver) OpenConnector(dsn string) (driver.Connector, error) {
	config, err := trino.ParseDSN(dsn)
	if err != nil {
		// Parse errors may contain the entire URL, including credentials.
		return nil, errors.New("invalid Trino DSN: check the URL, credentials, TLS and connection options")
	}
	connector, err := trino.NewConnector(config)
	if err != nil {
		return nil, errors.New("invalid Trino connector configuration: check TLS and connection options")
	}
	return trinoConnector{connector}, nil
}

type trinoConnector struct{ *trino.Connector }

func (trinoConnector) Driver() driver.Driver { return trinoDriver{} }

func (c trinoConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return trinoConn{conn.(*trino.Conn)}, nil
}

type trinoConn struct{ *trino.Conn }

func (c trinoConn) PrepareContext(ctx context.Context, statement string) (driver.Stmt, error) {
	return c.Conn.PrepareContext(ctx, strings.TrimSuffix(strings.TrimSpace(statement), ";"))
}
