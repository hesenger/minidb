package main

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/url"
	"sync"

	mssql "github.com/microsoft/go-mssqldb"
)

// notNow is the error of a server that does not take clients yet.
const notNow = 40613

// connect opens one connection, which ends when it is closed.
func connect(ctx context.Context, dsn string) (*sql.Conn, error) {
	from, err := mssql.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	// The driver does not look at the context while it waits for the answer to its login.
	var door dialed
	from.Dialer = &door
	db := sql.OpenDB(from)
	// The connection goes on without its pool, so it does not go back there.
	defer db.Close()
	defer context.AfterFunc(ctx, door.close)()
	return db.Conn(ctx)
}

// dialed keeps the connection that the driver made, to close it.
type dialed struct {
	lock sync.Mutex
	conn net.Conn
}

func (d *dialed) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, network, address)
	d.lock.Lock()
	defer d.lock.Unlock()
	d.conn = c
	return c, err
}

func (d *dialed) close() {
	d.lock.Lock()
	defer d.lock.Unlock()
	if d.conn != nil {
		d.conn.Close()
	}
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
