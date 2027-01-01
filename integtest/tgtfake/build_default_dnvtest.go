//go:build dnvtest

package tgtfake

// defaultBuild is the build a Fake plays when its Options name none: in a
// test binary built with the tag dnvtest, the test build, whose methods the
// test hooks call and which the agent of the test build accepts.
const defaultBuild = BuildTest
