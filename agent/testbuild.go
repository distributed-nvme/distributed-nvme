//go:build !dnvtest

package agent

// TakesTestBuild says whether this agent runs on the test build of dnv_tgt
// as well as on the product build (BuildRefusal): false in the product
// build of dnv-agent, which a node runs, since the test build of dnv_tgt
// carries fault-injection RPCs on its socket.
const TakesTestBuild = false
