package api_test

import (
	"encoding/json"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

func libraryCounters() library.ScanCounters { return library.ScanCounters{FilesAdded: 1} }
