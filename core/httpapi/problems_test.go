package httpapi

import (
	"errors"
	"fmt"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
)

// Every generated package has its own parameter error types; ParamError
// finds the parameter's name in any of them.
func TestParamName(t *testing.T) {
	for _, err := range []error{
		&coregen.InvalidParamFormatError{ParamName: "limit", Err: errors.New("x")},
		&coregen.RequiredParamError{ParamName: "cursor"},
		fmt.Errorf("wrapped: %w", &coregen.TooManyValuesForParamError{ParamName: "limit", Count: 2}),
	} {
		if got := paramName(err); got != "limit" && got != "cursor" {
			t.Errorf("%T: %q", err, got)
		}
	}
	if got := paramName(errors.New("plain")); got != "" {
		t.Errorf("plain error: %q", got)
	}
}
