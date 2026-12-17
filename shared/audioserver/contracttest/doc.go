// Package contracttest checks the real HTTP handler against shared/audiocore/api/neptone.yaml.
//
// It contains only tests. server_bootstrap_test.go is the single place that
// knows how to build and seed the server and where its routes are registered;
// contract_test.go is independent of the server's package layout.
package contracttest
