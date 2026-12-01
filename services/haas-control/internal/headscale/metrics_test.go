package headscale

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestRelayOutcome(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, "success"},
		{&Error{HTTPStatus: 404}, "rejected"},
		{&Error{HTTPStatus: 503}, "failure"},
		{fmt.Errorf("%w: dial tcp", ErrUnavailable), "failure"},
		{ErrTooLarge, "failure"},
		{context.Canceled, "canceled"},
		{errors.New("x"), "failure"},
	} {
		if got := relayOutcome(tc.err); got != tc.want {
			t.Errorf("relayOutcome(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
