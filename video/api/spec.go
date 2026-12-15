// Package apispec embeds the cuemarkd OpenAPI spec so the server can serve it and
// tests can walk it without a YAML or OpenAPI library.
package apispec

import _ "embed"

// YAML is the contents of api/cuemarkd.yaml.
//
//go:embed cuemarkd.yaml
var YAML []byte
