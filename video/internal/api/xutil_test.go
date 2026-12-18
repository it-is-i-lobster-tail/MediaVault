package api_test

import (
	"encoding/json"

	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
)

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

func libraryCounters() scan.Counters { return scan.Counters{FilesAdded: 1} }
