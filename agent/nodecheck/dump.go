package nodecheck

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
)

// The gather's reads of the node's data plane (dnagent.md CM6): the node's
// memory and the settings files of dnv_tgt, and the JSON dumps of each
// dnv_tgt process.

// node is the node's memory summary, its pool of 2 MiB hugepages, and the
// settings files of both roles' dnv_tgt and of the node preparation, each
// under a heading of its path; a file that is not there is noted.
func (g *gatherer) node(ctx context.Context, etcDir string) {
	var b strings.Builder
	paths := []string{meminfoPath, hugepagesDir + "/nr_hugepages",
		hugepagesDir + "/free_hugepages"}
	for _, role := range []string{RoleDn, RoleCn} {
		paths = append(paths, path.Join(etcDir, tgtEnvName(role)),
			path.Join(etcDir, tgtConfigName(role)))
	}
	paths = append(paths, path.Join(etcDir, nodeEnvName))
	for _, p := range paths {
		data, ok := g.readFile(ctx, p)
		if !ok {
			continue
		}
		g.note("read "+p, "done")
		fmt.Fprintf(&b, "[%s]\n%s\n", p, strings.TrimRight(data, "\n"))
	}
	g.put("node.txt", b.String())
}

// tgtReads are the reads the gather dumps of each dnv_tgt, in order, each a
// method that takes no params; tgtDumps adds framework_get_config for each
// subsystem after framework_get_subsystems, and
// nvmf_subsystem_get_controllers and nvmf_subsystem_get_listeners (the
// listeners, with their ANA states for a subsystem that reports ANA: a
// controller node's host-facing and transfer subsystems) for each
// subsystem after nvmf_get_subsystems.
var tgtReads = []string{
	tgt.MethodDnvTgtGetInfo,
	tgt.MethodFrameworkGetSubsystems,
	tgt.MethodBdevGetBdevs,
	tgt.MethodBdevGetIostat,
	tgt.MethodBdevLvolGetLvstores,
	tgt.MethodBdevLvolGetLvols,
	tgt.MethodBdevNvmeGetControllers,
	tgt.MethodNvmfGetSubsystems,
	tgt.MethodDnvMirrorGet,
	tgt.MethodDnvGateGet,
	tgt.MethodDnvConcatGet,
	tgt.MethodDnvStripeGet,
	tgt.MethodDnvStripeViewGet,
	tgt.MethodDnvBlk4kGet,
}

// tgtDumps reads one dnv_tgt on sock, each call under timeout of its own,
// and puts each answer, indented, in the archive under a folder named
// after the socket's path: <method>.json, and for the calls made per
// subsystem one object of every answer by its name. A call that fails is
// noted, and an error answer is kept in the member; a call that gets no
// answer ends the reads of that process, each skipped read noted, so that
// a dnv_tgt that does not answer costs the gather one timeout. Every call
// is a read: the gather changes nothing in dnv_tgt.
func (g *gatherer) tgtDumps(ctx context.Context, sock string,
	timeout time.Duration) {
	c := tgt.New(sock, tgt.Options{Conns: 1, Timeout: timeout})
	defer c.Close()
	dir := "tgt" + strings.ReplaceAll(path.Clean("/"+sock), "/", "_") + "/"
	stopped := ""
	call := func(method string, params any) (json.RawMessage, bool) {
		what := method + " on " + sock
		if stopped != "" {
			g.note(what, "skipped: "+stopped)
			return nil, false
		}
		raw, err := c.CallRaw(ctx, method, params)
		if err != nil {
			g.note(what, "failed: "+err.Error())
			if tgt.IsNoAnswer(err) {
				stopped = "dnv_tgt did not answer " + method
			}
			return errorJSON(err), false
		}
		g.note(what, "done")
		return raw, true
	}
	named := func(method, key string, names []string) {
		var b bytes.Buffer
		b.WriteString("{")
		for i, name := range names {
			raw, _ := call(method, map[string]string{key: name})
			if raw == nil {
				raw = errorJSON(fmt.Errorf("not read"))
			}
			if i > 0 {
				b.WriteString(",")
			}
			k, _ := json.Marshal(name)
			b.Write(k)
			b.WriteString(":")
			b.Write(raw)
		}
		b.WriteString("}")
		g.put(dir+method+".json", indentJSON(b.Bytes()))
	}
	for _, method := range tgtReads {
		raw, ok := call(method, nil)
		if raw != nil {
			g.put(dir+method+".json", indentJSON(raw))
		}
		switch {
		case method == tgt.MethodFrameworkGetSubsystems && ok:
			var subs []tgt.FrameworkSubsystem
			_ = json.Unmarshal(raw, &subs)
			names := make([]string, 0, len(subs))
			for _, s := range subs {
				names = append(names, s.Subsystem)
			}
			named(tgt.MethodFrameworkGetConfig, "name", names)
		case method == tgt.MethodNvmfGetSubsystems && ok:
			var subs []struct {
				Nqn string `json:"nqn"`
			}
			_ = json.Unmarshal(raw, &subs)
			nqns := make([]string, 0, len(subs))
			for _, s := range subs {
				nqns = append(nqns, s.Nqn)
			}
			named(tgt.MethodNvmfSubsystemGetControllers, "nqn", nqns)
			named(tgt.MethodNvmfSubsystemGetListeners, "nqn", nqns)
		}
	}
}

// errorJSON is a call's failure as the member that would hold its answer
// keeps it.
func errorJSON(err error) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{"error": err.Error()})
	return raw
}

// indentJSON is an answer indented for a person, as dnv_tgt wrote it when
// it is no JSON.
func indentJSON(raw []byte) string {
	var b bytes.Buffer
	if err := json.Indent(&b, raw, "", "  "); err != nil {
		return string(raw) + "\n"
	}
	b.WriteString("\n")
	return b.String()
}
