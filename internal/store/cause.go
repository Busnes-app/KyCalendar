package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"

	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
)

// Cause says for the log why the store failed: fixed text, with PostgreSQL's SQLSTATE or SQLite's
// result code. Never log the error itself: a driver's text can quote the value it refused, and with
// that a name or an address, or the database host and user it dialled.
func Cause(err error) string {
	var pg *pgconn.PgError
	var lite *sqlite.Error
	var network net.Error
	switch {
	case errors.As(err, &pg):
		return "PostgreSQL refused it, SQLSTATE " + pg.Code
	case errors.As(err, &lite):
		return fmt.Sprintf("SQLite refused it, code %d", lite.Code())
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, sql.ErrNoRows):
		return "a row is missing"
	case errors.Is(err, driver.ErrBadConn), errors.Is(err, sql.ErrConnDone), errors.As(err, new(*pgconn.ConnectError)), errors.As(err, &network):
		return "no connection"
	}
	return fmt.Sprintf("unexpected %T", err)
}

// LockTimeout reports whether err is a write that waited too long for another one and stored nothing.
func LockTimeout(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "55P03"
}

// LogText is for a step that talks to more than the store: Cause when a database driver's error is
// inside, or a network error, which names the address and can come from an open database connection;
// else the error's own text.
func LogText(err error) string {
	if errors.As(err, new(*pgconn.PgError)) || errors.As(err, new(*pgconn.ConnectError)) || errors.As(err, new(*sqlite.Error)) ||
		errors.As(err, new(*net.OpError)) || errors.As(err, new(*net.DNSError)) {
		return Cause(err)
	}
	return err.Error()
}
