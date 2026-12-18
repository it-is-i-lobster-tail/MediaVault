// Package edgecore is the core's half of the edge link (core/api/edge.yaml).
// Today it holds the link's generated code (edgegen): server interface,
// models and the client the edge node uses.
package edgecore

//go:generate go tool oapi-codegen -config ../api/edge-oapi-codegen.yaml ../api/edge.yaml
