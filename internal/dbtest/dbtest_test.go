package dbtest

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestIsGone(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"ordinary migration error", errors.New("syntax error at or near \"CREATE\""), false},
		{"unexpected EOF", io.ErrUnexpectedEOF, true},
		{"plain EOF", io.EOF, true},
		{"wrapped unexpected EOF", fmt.Errorf("applying migration 009_mailbox.sql: %w", io.ErrUnexpectedEOF), true},
		{"postmaster exit", errors.New("unexpected postmaster exit"), true},
		{"connection refused", errors.New("dial tcp 127.0.0.1:5432: connection refused"), true},
		{"pg admin shutdown", &pgconn.PgError{Code: "57P01"}, true},
		{"pg syntax error", &pgconn.PgError{Code: "42601"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsGone(tc.err); got != tc.want {
				t.Fatalf("IsGone(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
