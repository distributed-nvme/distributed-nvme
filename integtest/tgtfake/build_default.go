//go:build !dnvtest

package tgtfake

// defaultBuild is the build a Fake plays when its Options name none: in a
// test binary built without the tag dnvtest, the product build, which the
// product agent accepts.
const defaultBuild = BuildProduct
