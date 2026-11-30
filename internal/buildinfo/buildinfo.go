// Package buildinfo describes the build of the running bridge.
package buildinfo

// Info identifies a build of the bridge.
type Info struct {
	// Version is the semantic version, without a leading "v". A release build
	// carries its tag's version. An unreleased build carries the version
	// committed in version.txt with build metadata naming the commit, such as
	// "0.1.0+dev.3a54b2e", so it never sorts before the release it follows.
	Version string
	// Release reports whether the build was made from a release tag. It is
	// false for every unreleased build, including plain `go build`.
	Release bool
}
