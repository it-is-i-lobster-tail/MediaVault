package edgenode

import (
	"errors"
	"net/url"
	"strings"
)

// queryless returns err with the URL a transport error quotes cut to its
// origin and path: the core's address and the fixed route are worth a log
// line, while a query, a fragment or user information never belongs in
// one. errors.Is and errors.As still reach the cause.
func queryless(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	short := ""
	if u, perr := url.Parse(ue.URL); perr == nil {
		short = (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
	}
	if short == ue.URL {
		return err
	}
	return &querylessError{msg: strings.ReplaceAll(err.Error(), ue.URL, short), err: err}
}

type querylessError struct {
	msg string
	err error
}

func (e *querylessError) Error() string { return e.msg }

func (e *querylessError) Unwrap() error { return e.err }
