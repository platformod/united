module github.com/platformod/united/site

go 1.27.4

// Hextra is imported by hugo.yaml, not by Go code. Change this requirement with
// `hugo mod tidy` or `hugo mod get`; `go mod tidy` does not know about Hugo
// modules and would drop it.
require github.com/imfing/hextra v0.13.0
