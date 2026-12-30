// Command maporder runs the map-order check, standalone or as a vet
// tool: go vet -vettool=<binary> ./...
package main

import (
	"golang.org/x/tools/go/analysis/singlechecker"

	"github.com/moznion/go-sqletch/tools/maporder"
)

func main() { singlechecker.Main(maporder.Analyzer) }
