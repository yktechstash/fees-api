// Package billing holds the Bill workflow and its domain types. One Temporal
// workflow keeps one Bill from open to Invoice (spec R1). The package has no
// Encore imports, so plain `go test` and Temporal's test suite cover it.
package billing
