package main

import (
	"context"
	"database/sql"
	"errors"
	"net/url"

	mssql "github.com/microsoft/go-mssqldb"
)

// notNow is the error of a server that does not take clients yet.
const notNow = 40613

// connect opens one connection, which ends when it is closed.
func connect(ctx context.Context, dsn string) (*sql.Conn, error) {
	db, err := sql.Open("sqlserver", dsn)
	if err != nil {
		return nil, err
	}
	// The connection goes on without its pool, so it does not go back there.
	defer db.Close()
	return db.Conn(ctx)
}

func addressOf(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return dsn
	}
	return u.Host
}

// number is the one of an error that the server answered, or 0.
func number(err error) int32 {
	var e mssql.Error
	if errors.As(err, &e) {
		return e.Number
	}
	return 0
}

// ended says if the connection is of no use after this error: it is when the server answered.
func ended(err error) bool { return number(err) == 0 && !errors.Is(err, errMoved) }

// each reads the rows of a query into the same variables, one after another.
func each(ctx context.Context, c *sql.Conn, q string, into []any, do func() error) error {
	rows, err := c.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := rows.Scan(into...); err != nil {
			return err
		}
		if err := do(); err != nil {
			return err
		}
	}
	return rows.Err()
}
