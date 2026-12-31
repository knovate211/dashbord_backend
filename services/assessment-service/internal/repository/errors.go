package repository

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrInvalid marks a request the caller can fix: a missing name, a bad
// decision, a question that may not be used here.
var ErrInvalid = errors.New("invalid request")

// ErrConflict marks a request that clashes with what is already stored.
var ErrConflict = errors.New("conflict")

// userError carries a message written for the person at the screen. It reads as
// that message alone, with no "update section:" prefix, while errors.Is still
// finds the kind the handler maps to a status code.
type userError struct {
	kind error
	msg  string
}

func (e *userError) Error() string { return e.msg }
func (e *userError) Unwrap() error { return e.kind }

func invalidf(format string, args ...any) error {
	return &userError{kind: ErrInvalid, msg: fmt.Sprintf(format, args...)}
}

func conflictf(format string, args ...any) error {
	return &userError{kind: ErrConflict, msg: fmt.Sprintf(format, args...)}
}

// IsUnstorableText reports whether Postgres refused a value because of a
// character it cannot hold: a null character or invalid UTF-8 in text (22021),
// or an escaped null character in jsonb (22P05). That is the caller's input to
// fix, not a failure here.
func IsUnstorableText(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (pg.Code == "22021" || pg.Code == "22P05")
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// likeLiteral escapes the LIKE wildcards in typed search text, so an address
// with an underscore finds that address and not its neighbours.
func likeLiteral(s string) string { return likeEscaper.Replace(s) }

func notFoundf(format string, args ...any) error {
	return &userError{kind: ErrNotFound, msg: fmt.Sprintf(format, args...)}
}
