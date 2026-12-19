package edgenode

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// A link error keeps the core's origin and route but never the query,
// fragment or user information of the URL it quotes, and still unwraps to
// its cause.
func TestQuerylessDropsTheQuery(t *testing.T) {
	inner := &url.Error{Op: "Get", URL: "https://u:pw@core.example:8443/edge/v1/policy?wait_ms=25000#f", Err: context.DeadlineExceeded}
	err := fmt.Errorf("edgenode: link: %w", queryless(fmt.Errorf("wrapped: %w", inner)))
	got := err.Error()
	if !strings.Contains(got, "https://core.example:8443/edge/v1/policy") {
		t.Errorf("origin and route lost: %s", got)
	}
	for _, leak := range []string{"?", "wait_ms", "#", "pw", "u:"} {
		if strings.Contains(got, leak) {
			t.Errorf("%q in %s", leak, got)
		}
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Error("the cause no longer unwraps")
	}
	var ue *url.Error
	if !errors.As(err, &ue) {
		t.Error("the url.Error no longer unwraps")
	}
	plain := errors.New("no url")
	if queryless(plain) != plain {
		t.Error("an error without a URL was changed")
	}
}
