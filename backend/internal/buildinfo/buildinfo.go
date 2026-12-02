// Package buildinfo holds the source revision stamped into a release binary.
package buildinfo

// Revision is the git commit that produced this binary.
// Release builds set it with -ldflags -X. A development build keeps "dev".
// A dirty tree uses the commit with a "-dirty" suffix.
var Revision = "dev"
