// Package apispec embeds the MediaVault OpenAPI spec so the server can serve it and
// tests can walk it without a YAML or OpenAPI library.
package apispec

import _ "embed"

// YAML is the contents of api/video.yaml.
//
//go:embed video.yaml
var YAML []byte
