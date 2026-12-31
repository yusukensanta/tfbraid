package postgres

import (
	"context"
	"errors"
	"net"
	"regexp"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrInDoubt means that nobody answered a commit: what was written is stored
// or it is not, and this process cannot tell which.
var ErrInDoubt = errors.New("the answer of Postgres to the commit did not come, so it cannot be told whether this was stored")

// unanswered is the error of a commit: ErrInDoubt, and what the driver said.
type unanswered struct{ cause error }

func (u *unanswered) Error() string   { return ErrInDoubt.Error() + ": " + u.cause.Error() }
func (u *unanswered) Unwrap() []error { return []error{ErrInDoubt, u.cause} }

// Brief is the text for a report: what the driver said is for the log.
func (u *unanswered) Brief() string {
	return ErrInDoubt.Error() + " (the reason is in the log of this run, on standard error)"
}

// failure is what the driver or the server said, with what tfbraid was
// doing. A report gets that, how the server named the error by its code, and
// nothing that either of them wrote: a message of the server has the names of
// roles, tables, and values, and one of the driver the name of the role
// (DESIGN.md 13.10).
type failure struct {
	what string
	err  error
}

func (f *failure) Error() string { return f.what + ": " + f.err.Error() }
func (f *failure) Unwrap() error { return f.err }

var sqlState = regexp.MustCompile(`^[0-9A-Z]{5}$`)

// states says what a person can do about the errors that a setup meets.
var states = map[string]string{
	"28000": ", the role may not log in from here",
	"28P01": ", the password of the role is wrong",
	"3D000": ", there is no such database",
	"42501": ", the role lacks a right",
	"42P01": ", a table is missing",
	"25006": ", the session or the server only reads",
	"53300": ", the server has no connection left",
	"55P03": ", another session held a lock for too long",
	"57014": ", the statement took too long or was canceled",
	"25P03": ", the session waited too long inside a transaction",
	"57P01": ", the server is shutting down",
}

// Brief is the text for a report.
func (f *failure) Brief() string {
	var answer *pgconn.PgError
	var network net.Error
	said := "the connection failed"
	switch {
	case errors.As(f.err, &answer) && sqlState.MatchString(answer.Code):
		said = "Postgres answered with the SQLSTATE " + answer.Code + states[answer.Code]
	case errors.Is(f.err, context.Canceled):
		said = "it was canceled"
	case errors.Is(f.err, context.DeadlineExceeded) || errors.As(f.err, &network) && network.Timeout():
		said = "it took too long"
	}
	text := f.what + ": " + said + " (the reason is in the log of this run, on standard error)"
	if errors.Is(f.err, ErrInDoubt) {
		text += ". " + ErrInDoubt.Error()
	}
	return text
}

// failed wraps an error of the driver. The errors of tfbraid, which have
// their own words, pass as they are.
func failed(what string, err error) error {
	var own *failure
	switch {
	case err == nil:
		return nil
	case errors.As(err, &own):
		return err
	}
	return &failure{what: what, err: err}
}

// state is the code by which the server named an error, or "".
func state(err error) string {
	var answer *pgconn.PgError
	if errors.As(err, &answer) {
		return answer.Code
	}
	return ""
}
