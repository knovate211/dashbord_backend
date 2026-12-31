package handler

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestWrapUnstorableText(t *testing.T) {
	for code, want := range map[string]codes.Code{
		"22021": codes.InvalidArgument, "22P05": codes.InvalidArgument, "42601": codes.Internal,
	} {
		err := wrap(fmt.Errorf("check company name: %w", &pgconn.PgError{Code: code, Message: "invalid byte sequence"}))
		if got := status.Code(err); got != want {
			t.Errorf("SQLSTATE %s: %v, want %v", code, got, want)
		}
	}
}
