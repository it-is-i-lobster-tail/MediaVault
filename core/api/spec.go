// Package coreapi embeds the MediaVault core OpenAPI spec (accounts and
// sign-in) so the server and tests can read it without a YAML library.
package coreapi

import _ "embed"

// YAML is the contents of core.yaml.
//
//go:embed core.yaml
var YAML []byte
