//go:build dnvtest

package agent

// TakesTestBuild says whether this agent runs on the test build of dnv_tgt
// as well as on the product build (BuildRefusal): true in the test build of
// dnv-agent, dnv-agent-test, which the lane's suites run beside the test
// build of dnv_tgt, whose RPCs its hooks call.
const TakesTestBuild = true
