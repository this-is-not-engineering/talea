package api

import (
	"maps"
	"reflect"
	"slices"
)

// Operation is one entry of the table, as the generator of the package client
// reads it.
type Operation struct {
	Name    string
	Text    string // of the MCP tool; empty: not a tool
	In, Out reflect.Type
}

// Table gives the operations, the type of the answer of an upload and the error
// codes, for tools/clientgen.
func Table() (ops []Operation, upload reflect.Type, codes []string) {
	for _, o := range operations() {
		ops = append(ops, Operation{o.name, o.text, o.it, o.ot})
	}
	return ops, reflect.TypeFor[uploaded](), slices.Sorted(maps.Keys(statuses))
}
