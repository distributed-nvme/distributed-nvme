package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// agentMethods are the JSON-RPC methods the agents and their test hooks
// call: each is a step of some script.
var agentMethods = []string{
	// Start-up, and checking it.
	tgt.MethodDnvTgtGetInfo, tgt.MethodBdevSetOptions, tgt.MethodNvmfSetConfig,
	tgt.MethodFrameworkStartInit, tgt.MethodFrameworkWaitInit, tgt.MethodFrameworkGetConfig,
	tgt.MethodNvmfCreateTransport, tgt.MethodNvmfGetTransports, tgt.MethodBdevNvmeSetOptions,
	tgt.MethodBdevLvolSetOptions, tgt.MethodSockImplSetOptions, tgt.MethodNvmfSetMaxSubsystems,
	tgt.MethodIobufSetOptions,
	// Probes and counters.
	tgt.MethodBdevGetBdevs, tgt.MethodBdevGetIostat,
	// Disks, legs, sources.
	tgt.MethodBdevAioCreate, tgt.MethodBdevNvmeAttachController,
	tgt.MethodBdevNvmeDetachController, tgt.MethodBdevNvmeGetControllers,
	tgt.MethodDnvBlk4kCreate,
	// NVMe-oF.
	tgt.MethodNvmfCreateSubsystem, tgt.MethodNvmfDeleteSubsystem, tgt.MethodNvmfGetSubsystems,
	tgt.MethodNvmfSubsystemAddNs, tgt.MethodNvmfSubsystemRemoveNs,
	tgt.MethodNvmfSubsystemAddListener, tgt.MethodNvmfSubsystemListenerSetAnaState,
	tgt.MethodNvmfSubsystemGetListeners, tgt.MethodNvmfSubsystemAddHost,
	tgt.MethodNvmfSubsystemRemoveHost, tgt.MethodNvmfSubsystemGetControllers,
	// Stores and lvols.
	tgt.MethodBdevLvolGetLvols, tgt.MethodBdevLvolCreate, tgt.MethodBdevLvolGrowLvstore,
	tgt.MethodBdevLvolSnapshot, tgt.MethodBdevLvolClone, tgt.MethodBdevLvolCloneBdev,
	tgt.MethodBdevLvolGetLvstores, tgt.MethodBdevLvolCreateLvstore, tgt.MethodBdevLvolDelete,
	tgt.MethodBdevLvolLoadLvstore, tgt.MethodBdevLvolUnloadLvstore,
	tgt.MethodBdevLvolGetLvstoreUsedClusters, tgt.MethodBdevLvolGetAllocatedClusters,
	tgt.MethodBdevLvolHydrate, tgt.MethodBdevLvolDetachParentBdev, tgt.MethodBdevLvolSetParentBdev,
	// dnv_mirror.
	tgt.MethodDnvMirrorCreate, tgt.MethodDnvMirrorStart, tgt.MethodDnvMirrorStop,
	tgt.MethodDnvMirrorDelete, tgt.MethodDnvMirrorFreeze, tgt.MethodDnvMirrorGet,
	tgt.MethodDnvMirrorAddLeg, tgt.MethodDnvMirrorReaddLeg, tgt.MethodDnvMirrorReplaceLeg,
	tgt.MethodDnvMirrorRemoveLeg, tgt.MethodDnvMirrorFailLeg, tgt.MethodDnvMirrorSetDataRegions,
	tgt.MethodDnvMirrorScrub, tgt.MethodDnvMirrorSetOptions, tgt.MethodDnvMirrorReadSuperblock,
	// dnv_gate.
	tgt.MethodDnvGateCreate, tgt.MethodDnvGateDelete, tgt.MethodDnvGateAttach,
	tgt.MethodDnvGateSuspend, tgt.MethodDnvGateResume, tgt.MethodDnvGateSetMode,
	tgt.MethodDnvGateSetLease, tgt.MethodDnvGateSetOptions, tgt.MethodDnvGateGet,
	// dnv_concat, dnv_stripe and its views.
	tgt.MethodDnvConcatCreate, tgt.MethodDnvConcatAppend, tgt.MethodDnvConcatDelete,
	tgt.MethodDnvConcatGet, tgt.MethodDnvStripeCreate, tgt.MethodDnvStripeDelete,
	tgt.MethodDnvStripeGet, tgt.MethodDnvStripeViewCreate, tgt.MethodDnvStripeViewDelete,
	// The test build's hooks.
	tgt.MethodDnvtestReadRaw, tgt.MethodBdevErrorCreate, tgt.MethodBdevErrorDelete,
	tgt.MethodBdevDelayCreate, tgt.MethodBdevDelayDelete,
}

// testMethods are the test build's RPCs the cases use besides the agents'
// own hooks: each is a step of some script too.
var testMethods = []string{
	tgt.MethodDnvtestIo, tgt.MethodDnvtestIoStatus, tgt.MethodDnvtestClose,
	tgt.MethodDnvtestLoadStart, tgt.MethodDnvtestLoadStatus, tgt.MethodDnvtestLoadStop,
	tgt.MethodDnvtestVerify, tgt.MethodBdevErrorInjectError, tgt.MethodBdevDelayUpdateLatency,
	tgt.MethodBdevPassthruCreate, tgt.MethodBdevPassthruDelete,
}

// agentRefusals are the answers the agents tell apart, each as a method and
// a mark that one of its steps expects: an errno ("EBUSY"), a class of
// agent/tgt ("not_found"), a code ("-32603"), "any" for an error whatever it
// is (an error row), or "text:" and a text the expected message holds, where
// the agents read the message itself. Refusals no script can make happen on
// demand are left out: a snapshot's EPERM and EBUSY, an unload's ENOMEM, a
// load's ENOMEM and EPERM (auto examine is off in both role configs), a
// re-add's EBUSY, ENOTSUP and ENOENT, a remove's EALREADY (its slot is
// already being removed) and an add's EBUSY, which need a race or a corrupt
// superblock, and a hydrate's timeout on a silent source.
var agentRefusals = [][2]string{
	{tgt.MethodBdevAioCreate, "any"},
	{tgt.MethodBdevNvmeAttachController, "any"},
	{tgt.MethodBdevNvmeDetachController, "not_found"},
	{tgt.MethodBdevNvmeGetControllers, "not_found"},
	{tgt.MethodNvmfDeleteSubsystem, "not_found"},
	{tgt.MethodNvmfGetSubsystems, "not_found"},
	{tgt.MethodNvmfSubsystemRemoveHost, "remove_host_timeout"},
	{tgt.MethodNvmfSubsystemRemoveHost, "not_found"},
	{tgt.MethodNvmfSubsystemRemoveHost, "-32603"},
	{tgt.MethodBdevLvolSnapshot, "ENODEV"},
	{tgt.MethodBdevLvolSnapshot, "EEXIST"},
	{tgt.MethodBdevLvolSnapshot, "EINVAL"},
	{tgt.MethodBdevLvolDelete, "EPERM"},
	{tgt.MethodBdevLvolDelete, "EBUSY"},
	{tgt.MethodBdevLvolDelete, "not_found"},
	{tgt.MethodBdevLvolUnloadLvstore, "ENODEV"},
	{tgt.MethodBdevLvolUnloadLvstore, "EIO"},
	{tgt.MethodBdevLvolUnloadLvstore, "EBUSY"},
	{tgt.MethodBdevLvolLoadLvstore, "EILSEQ"},
	{tgt.MethodBdevLvolLoadLvstore, "ENODEV"},
	{tgt.MethodBdevLvolLoadLvstore, "EEXIST"},
	{tgt.MethodBdevLvolLoadLvstore, "EBUSY"},
	{tgt.MethodDnvMirrorStart, "EAGAIN"},
	{tgt.MethodDnvMirrorStart, "text:healthy legs missing:"},
	{tgt.MethodDnvMirrorStart, "EIO"},
	{tgt.MethodDnvMirrorStart, "ENOENT"},
	{tgt.MethodDnvMirrorStart, "EINVAL"},
	{tgt.MethodDnvMirrorStart, "text:the lease of group"},
	{tgt.MethodDnvMirrorCreate, "text:the lease of group"},
	{tgt.MethodDnvMirrorReaddLeg, "EALREADY"},
	{tgt.MethodDnvMirrorReaddLeg, "ESTALE"},
	{tgt.MethodDnvMirrorReaddLeg, "EPERM"},
	{tgt.MethodDnvMirrorReaddLeg, "EINVAL"},
	{tgt.MethodDnvMirrorReaddLeg, "text:no usable superblock"},
	{tgt.MethodDnvMirrorRemoveLeg, "ENOENT"},
	{tgt.MethodDnvMirrorRemoveLeg, "EBUSY"},
	{tgt.MethodDnvMirrorRemoveLeg, "text:last healthy"},
	{tgt.MethodDnvMirrorRemoveLeg, "text:is filling"},
	{tgt.MethodDnvMirrorAddLeg, "ENOSPC"},
	{tgt.MethodDnvMirrorSetDataRegions, "ESTALE"},
	{tgt.MethodDnvGateSuspend, "ETIMEDOUT"},
	{tgt.MethodDnvGateResume, "ENODEV"},
	{tgt.MethodDnvConcatDelete, "not_found"},
	{tgt.MethodDnvStripeDelete, "EBUSY"},
	{tgt.MethodDnvBlk4kCreate, "any"},
	{tgt.MethodBdevErrorDelete, "not_found"},
	{tgt.MethodBdevDelayDelete, "not_found"},
	{tgt.MethodBdevErrorCreate, "method_missing"},
	{tgt.MethodBdevDelayCreate, "method_missing"},
	{tgt.MethodDnvtestReadRaw, "method_missing"},
	{tgt.MethodSockImplSetOptions, "wrong_state"},
	{tgt.MethodBdevSetOptions, "wrong_state"},
	{tgt.MethodNvmfSetConfig, "wrong_state"},
	{tgt.MethodNvmfSetMaxSubsystems, "wrong_state"},
	{tgt.MethodIobufSetOptions, "wrong_state"},
	{tgt.MethodFrameworkStartInit, "wrong_state"},
}

// fakeOwes are the items of the agents' surface (as uncovered names them)
// that only steps the fake does not run yet hold dnv_tgt to: the steps of
// fakeSkips' scripts and fakeGaps' steps. The lane's run holds dnv_tgt to
// them; the fake's run does not, until the fake gets the fix each names. The
// list is exact: an item the fake's run comes to hold, or a new one it does
// not, fails TestTheFakeIsHeldToWhatTheAgentsCall.
var fakeOwes = map[string]string{
	tgt.MethodDnvtestReadRaw:  fixDnvtest,
	tgt.MethodDnvtestClose:    fixDnvtest,
	tgt.MethodDnvtestIo:       fixTimedIO,
	tgt.MethodDnvtestIoStatus: fixTimedIO,
	tgt.MethodNvmfSubsystemRemoveHost + " remove_host_timeout": fixTimedIO,
	tgt.MethodDnvGateSuspend + " ETIMEDOUT":                    fixTimedIO,
	tgt.MethodBdevLvolDelete + " EBUSY":                        fixHydrate,
	tgt.MethodBdevLvolUnloadLvstore + " EBUSY":                 fixHydrate,
	tgt.MethodBdevLvolLoadLvstore + " EBUSY":                   fixSlowLoad,
	tgt.MethodDnvtestLoadStart:                                 fixLoads,
	tgt.MethodDnvtestLoadStatus:                                fixLoads,
	tgt.MethodDnvtestLoadStop:                                  fixLoads,
	tgt.MethodDnvtestVerify:                                    fixLoads,
}

// configSubsystems are the subsystems whose framework_get_config a script
// reads on each role: where the role configs' settings show.
var configSubsystems = []string{"sock", "bdev", "nvmf", "iobuf"}

// covered is what steps hold the target to: the methods they call (a step
// that wants the method missing does not count), the refusal marks and the
// message texts of their error expectations, and the framework_get_config
// subsystems they read per role.
type covered struct {
	methods  map[string]bool
	refusals map[[2]string]bool
	texts    map[string][]string
	configs  map[[2]string]bool
	lost     bool
}

// coverage reads what the steps of scripts hold the target to; held, when
// not nil, picks the steps that count, by script and index.
func coverage(scripts []*Script, held func(s *Script, i int) bool) covered {
	c := covered{methods: map[string]bool{}, refusals: map[[2]string]bool{},
		texts: map[string][]string{}, configs: map[[2]string]bool{}}
	for _, s := range scripts {
		background := map[string]string{}
		for i, st := range s.Steps {
			method := st.Method
			if st.Background != "" {
				background[st.Background] = st.Method
			}
			if st.Join != "" {
				method = background[st.Join]
			}
			if method == "" || held != nil && !held(s, i) {
				continue
			}
			e := st.Expect.Error
			if e == nil || e.Class != "method_missing" {
				c.methods[method] = true
			}
			if e != nil {
				c.refusals[[2]string{method, "any"}] = true
				if e.Errno != "" {
					c.refusals[[2]string{method, e.Errno}] = true
				}
				if e.Class != "" {
					c.refusals[[2]string{method, e.Class}] = true
				}
				if e.Code != nil {
					c.refusals[[2]string{method, fmt.Sprint(*e.Code)}] = true
				}
				for _, text := range []string{e.Contains, e.Message} {
					if text != "" {
						c.texts[method] = append(c.texts[method], text)
					}
				}
			}
			if method == tgt.MethodFrameworkGetConfig && st.Expect.Result != nil {
				var p struct {
					Name string `json:"name"`
				}
				json.Unmarshal(st.Params, &p)
				role := st.On
				if role == "" {
					role = s.Role
				}
				c.configs[[2]string{role, p.Name}] = true
			}
			if method == tgt.MethodDnvGateSetLease && st.Expect.Result != nil {
				var r struct {
					Lost bool `json:"lost"`
				}
				if json.Unmarshal(st.Expect.Result, &r) == nil && r.Lost {
					c.lost = true
				}
			}
		}
	}
	return c
}

// holds says whether c holds the target to the refusal mark r of method m.
func (c covered) holds(m, r string) bool {
	if text, ok := strings.CutPrefix(r, "text:"); ok {
		for _, t := range c.texts[m] {
			if strings.Contains(t, text) {
				return true
			}
		}
		return false
	}
	return c.refusals[[2]string{m, r}]
}

// uncovered names, in order, every item of the agents' surface c misses: a
// method by its name, a refusal as the method and its mark, a role's start-up
// settings as "framework_get_config ROLE SUBSYSTEM", and the lease's loss as
// "dnv_gate_set_lease lost".
func uncovered(c covered) []string {
	var out []string
	for _, m := range append(append([]string(nil), agentMethods...), testMethods...) {
		if !c.methods[m] {
			out = append(out, m)
		}
	}
	for _, r := range agentRefusals {
		if !c.holds(r[0], r[1]) {
			out = append(out, r[0]+" "+r[1])
		}
	}
	for _, role := range []string{roleDN, roleCN} {
		for _, sub := range configSubsystems {
			if !c.configs[[2]string{role, sub}] {
				out = append(out, tgt.MethodFrameworkGetConfig+" "+role+" "+sub)
			}
		}
	}
	if !c.lost {
		out = append(out, tgt.MethodDnvGateSetLease+" lost")
	}
	return out
}

// TestScriptsCoverWhatTheAgentsCall holds the scripts to the agents' surface,
// as the lane runs them: every method of the agents and of the cases' test
// hooks, every refusal the agents tell apart that a script can make happen,
// both roles' start-up settings in framework_get_config, and the answer
// "lost" of dnv_gate_set_lease.
func TestScriptsCoverWhatTheAgentsCall(t *testing.T) {
	scripts, err := LoadScripts(builtinScripts())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range uncovered(coverage(scripts, nil)) {
		t.Errorf("no script holds dnv_tgt to %s", item)
	}
}

// TestTheFakeIsHeldToWhatTheAgentsCall holds the fake's run to the same
// surface, counting only the steps the fake runs and passes: what it misses
// is exactly fakeOwes.
func TestTheFakeIsHeldToWhatTheAgentsCall(t *testing.T) {
	scripts, err := LoadScripts(builtinScripts())
	if err != nil {
		t.Fatal(err)
	}
	missed := map[string]bool{}
	for _, item := range uncovered(coverage(scripts, heldByTheFake)) {
		missed[item] = true
		if fakeOwes[item] == "" {
			t.Errorf("the fake's run holds the fake to no step of %s: fix the fake, or list the "+
				"item in fakeOwes with the fix it waits for", item)
		}
	}
	for _, item := range sortedKeys(fakeOwes) {
		if !missed[item] {
			t.Errorf("fakeOwes lists %s, which the fake's run holds the fake to (or which is no "+
				"item of the surface): remove it", item)
		}
	}
}

// TestCoverageSeesWhatIsMissing checks the coverage test's own reading: a
// script set without a method or a refusal shows the gap.
func TestCoverageSeesWhatIsMissing(t *testing.T) {
	s, err := ParseScript([]byte(`{"name": "x", "doc": "d", "role": "cn", "setup": {}, "steps": [
		{"method": "dnv_gate_resume", "params": {"name": "g"}, "expect": {"error": {"errno": "ENODEV"}}},
		{"method": "bdev_lvol_hydrate", "params": {"name": "v", "start_cluster": 0, "num_clusters": 1},
		 "background": "h"},
		{"join": "h", "expect": {"error": {"code": -16, "errno": "EBUSY"}}},
		{"method": "framework_get_config", "params": {"name": "iobuf"}, "expect": {"result": []}},
		{"method": "dnv_gate_set_lease", "params": {"name": "g", "clear": true}, "expect": {"result": {"lost": false}}},
		{"method": "dnv_mirror_start", "params": {"name": "m"},
		 "expect": {"error": {"errno": "EAGAIN", "contains": "start refused: healthy legs missing: 1"}}},
		{"method": "dnvtest_read_raw", "params": {"bdev": "b"}, "expect": {"error": {"class": "method_missing"}}},
		{"method": "dnv_mirror_get", "params": {"name": "m"}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	c := coverage([]*Script{s}, nil)
	for _, want := range [][2]string{
		{tgt.MethodDnvGateResume, "ENODEV"}, {tgt.MethodDnvGateResume, "any"},
		{tgt.MethodBdevLvolHydrate, "EBUSY"}, {tgt.MethodBdevLvolHydrate, "-16"},
		{tgt.MethodDnvMirrorStart, "text:healthy legs missing:"},
		{tgt.MethodDnvtestReadRaw, "method_missing"},
	} {
		if !c.holds(want[0], want[1]) {
			t.Errorf("coverage misses %v", want)
		}
	}
	for _, not := range [][2]string{
		{tgt.MethodDnvGateResume, "EBUSY"}, {tgt.MethodDnvMirrorStart, "text:last healthy"},
		{tgt.MethodDnvGateResume, "text:healthy legs missing:"},
	} {
		if c.holds(not[0], not[1]) {
			t.Errorf("coverage sees %v, which no step expects", not)
		}
	}
	if !c.configs[[2]string{roleCN, "iobuf"}] || c.configs[[2]string{roleDN, "iobuf"}] {
		t.Errorf("configs %v, want cn iobuf only", c.configs)
	}
	if c.methods[tgt.MethodDnvGateGet] || !c.methods[tgt.MethodBdevLvolHydrate] {
		t.Errorf("methods %v", c.methods)
	}
	if c.methods[tgt.MethodDnvtestReadRaw] {
		t.Errorf("a step that wants the method missing counts as a call of it")
	}
	if c.lost {
		t.Errorf("coverage reads lost false as lost")
	}
	missing := strings.Join(uncovered(c), "\n")
	for _, want := range []string{tgt.MethodDnvGateGet, tgt.MethodDnvtestReadRaw,
		tgt.MethodDnvMirrorRemoveLeg + " text:last healthy", "framework_get_config dn iobuf",
		"dnv_gate_set_lease lost"} {
		if !strings.Contains("\n"+missing+"\n", "\n"+want+"\n") {
			t.Errorf("uncovered lacks %q:\n%s", want, missing)
		}
	}
	for _, not := range []string{tgt.MethodDnvMirrorGet, tgt.MethodDnvMirrorStart + " text:healthy legs missing:",
		"framework_get_config cn iobuf"} {
		if strings.Contains("\n"+missing+"\n", "\n"+not+"\n") {
			t.Errorf("uncovered names %q, which the script holds:\n%s", not, missing)
		}
	}

	// Only the steps held count.
	h := coverage([]*Script{s}, func(_ *Script, i int) bool { return i != 0 && i != 2 })
	if h.holds(tgt.MethodDnvGateResume, "ENODEV") || h.holds(tgt.MethodBdevLvolHydrate, "EBUSY") ||
		h.methods[tgt.MethodDnvGateResume] {
		t.Errorf("coverage counts a step held out: %v", h.refusals)
	}
	if !h.methods[tgt.MethodFrameworkGetConfig] {
		t.Errorf("coverage misses a step held: %v", h.methods)
	}
}
