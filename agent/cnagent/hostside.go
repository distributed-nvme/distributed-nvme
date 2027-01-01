package cnagent

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/agent/tgt"
	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// The host side of a cntlr (cnagent.md CN16, CN33, CN41, CN51): the
// host-facing subsystems of nqn_to_subsystem, their namespaces over the
// namespaces' gates, the agent's listener with one ANA group per namespace
// (anagrpid = the namespace's index), the allowed hosts, and the ANA states
// the role and the level want. The steps write the rows of the conditions they
// find (an error, a wait, a differing ANA state); the reading at the pass's
// end writes every row of an object that stands as wanted.

// hostRemovalPeriod is the period of the poll of a removed host's
// controllers, in the call and in its waiter.
const hostRemovalPeriod = 200 * time.Millisecond

// hostSide is step 4 for the host-facing subsystems of nqn_to_subsystem: a
// subsystem per NQN (serial, model dnv, ANA reporting, the cntlid range of
// the cntlr's slot), one gate per namespace (no base; hold on error with
// the request's hold; on a primary the lease group and term), the
// namespaces (nsid and anagrpid = the namespace's index, its uuid and
// nguid; an index a dropped namespace's gate holds freed first,
// freeReusedIndexes), the listener at the agent's address with every group
// inaccessible, the hosts (added; removed only once every gate of the
// subsystem is idle, a removal's poll 30 s in the call, then a waiter per
// subsystem and host). A shared NQN is built by its owner alone
// (pass.nqnOwner): another cntlr naming it builds nothing under it, and the
// reading writes its RES_REASON_SHARED_NQN row. It writes the rows
// Subsystem, Namespace and Gate of the conditions it finds, and answers the
// namespaces whose gate and namespace stand.
func (p *pass) hostSide(primary bool) []nsRef {
	if !p.layers.has(layerSubsystem) {
		return nil
	}
	byNqn := map[string][]nsRef{}
	for _, r := range nsRefs(p.req) {
		byNqn[r.nqn] = append(byNqn[r.nqn], r)
	}
	var ready []nsRef
	for _, nqn := range slices.Sorted(maps.Keys(p.req.GetNqnToSubsystem())) {
		ss := p.req.GetNqnToSubsystem()[nqn]
		if owner, _ := p.nqnOwner(nqn); owner != p.key {
			continue
		}
		row := p.rows.Subsystem(ss.GetSsId())
		if _, ok := p.ensureSubsystem(row, nqn, subsystemSerial(ss),
			subsystemModel(ss)); !ok {
			continue
		}
		if p.layers.has(layerNamespaces) {
			p.freeReusedIndexes(nqn, byNqn[nqn])
			for _, r := range byNqn[nqn] {
				if p.namespace(r, primary) {
					ready = append(ready, r)
				}
			}
		}
		p.ensureListener(row, nqn)
		p.ensureHosts(row, nqn, ss.GetAllowedHosts(), &p.removalBegin)
	}
	return ready
}

// freeReusedIndexes (cnagent.md CN16, CN21) frees, before step 4 builds the
// namespaces refs of subsystem nqn, each NSID the request gives to another
// namespace than the one whose gate holds it, when that gate is one the
// sweep removes by its rules: a dropped gate (droppedGate) past its grace
// or in the prompt set (CnAgentServer.pastGrace). It makes the sweep's step
// for it, deleteGate (released, its namespaces removed once it is idle,
// deleted), so that the new namespace is built in this pass; a gate that
// does not go is left to step 15, and ensureNamespace writes the new
// namespace's row. It judges the probe's listings as they stand when step 4
// reaches nqn: it removes nothing when one read so far did not answer. A
// listing read after the removal that does not answer (nqn's listeners,
// which ensureListener reads afresh in this step right after the
// namespaces, or a store's lvols, which a later step reads) makes step 15
// remove nothing but does not undo this removal.
func (p *pass) freeReusedIndexes(nqn string, refs []nsRef) {
	sub, known := p.probe.Subsystem(nqn)
	if !known || sub == nil || len(p.probe.Failures()) > 0 {
		return
	}
	tried := false
	for _, r := range refs {
		gate := p.gateOf(r)
		for _, cur := range sub.Namespaces {
			if cur.Nsid != r.ns.GetNsIdx() || cur.BdevName == gate {
				continue
			}
			if p.droppedGate(cur.BdevName) && p.s.pastGrace(cur.BdevName) {
				p.deleteGate(cur.BdevName)
				tried = true
			}
		}
	}
	if tried {
		p.probe.RefreshSubsystem(nqn)
	}
}

// droppedGate reports whether gate name is one the sweep of this pass may
// remove (sweepCntlr): a namespace's gate of this cluster, this controller
// node and this pool by its name (common.ParseObjName) that no held request
// of the node wants (CnAgentServer.wantedByAll).
func (p *pass) droppedGate(name string) bool {
	n, ok := common.ParseObjName(name)
	if !ok || n.Kind != common.ObjKindCnGate || n.ClusterId != p.ids.c ||
		n.NodeId != p.ids.cn {
		return false
	}
	if sp, _ := n.SpId(); sp != p.ids.sp {
		return false
	}
	_, wanted := p.s.wantedByAll(p.ids.c, p.ids.cn)[name]
	return !wanted
}

// subsystemSerial is the serial of a host-facing subsystem: the request's,
// or the serial of its id when the request carries none.
func subsystemSerial(ss *pb.Subsystem) string {
	if s := ss.GetSerial(); s != "" {
		return s
	}
	return common.NvmeSerial(ss.GetSsId())
}

// subsystemModel is the model of a host-facing subsystem: the request's,
// written verbatim, or dnv's when the request carries none.
func subsystemModel(ss *pb.Subsystem) string {
	if m := ss.GetModel(); m != "" {
		return m
	}
	return common.NvmeModel
}

// noteRow writes a condition on a row unless the pass already wrote it with
// a status as bad: a subsystem's row carries the worst of its subsystem's,
// listener's and hosts' conditions, the first written of equal ones.
func noteRow(ref rowRef, resName string, status pb.ResStatus, details string) {
	if cur, ok := ref.Status(); ok && !worse(status, cur) {
		return
	}
	ref.Set(resName, status, details, pb.ResReason_RES_REASON_NONE)
}

// noteFailed is noteRow of the ERROR of a step whose call failed
// (rowRef.Failed): the pass's verdict names it.
func noteFailed(ref rowRef, resName, details string) {
	if cur, ok := ref.Status(); ok &&
		!worse(pb.ResStatus_RES_STATUS_ERROR, cur) {
		return
	}
	ref.Failed(resName, details)
}

// ensureSubsystem makes the subsystem nqn stand with serial, model, ANA
// reporting, no host allowed but the listed ones and the cntlid range of
// the cntlr's slot, and answers it. A subsystem of another model, or one
// that allows any host, is foreign: an error on row, never touched. One
// whose serial or cntlid range differs is deleted and created again, but
// not while a gate of it holds IO (a pending row). A listing that did not
// answer builds nothing and writes no row: the reading writes it. Transfer
// subsystems (clones.go) are made by it too.
func (p *pass) ensureSubsystem(row rowRef, nqn, serial,
	model string) (*tgt.NvmfSubsystem, bool) {
	slot := p.req.GetCntlr().GetCntlidSlot()
	lo, hi, ok := common.CntlidRange(slot)
	if !ok {
		noteRow(row, nqn, pb.ResStatus_RES_STATUS_ERROR,
			fmt.Sprintf("cntlid slot %d is out of range", slot))
		return nil, false
	}
	sub, known := p.probe.Subsystem(nqn)
	if !known {
		return nil, false
	}
	if sub != nil {
		if sub.ModelNumber != model || sub.AllowAnyHost {
			noteRow(row, nqn, pb.ResStatus_RES_STATUS_ERROR, fmt.Sprintf(
				"a foreign subsystem holds the NQN (model %q, allow_any_host "+
					"%t): not touched", sub.ModelNumber, sub.AllowAnyHost))
			return nil, false
		}
		var diff []string
		if sub.SerialNumber != serial {
			diff = append(diff, fmt.Sprintf("serial %s, want %s",
				sub.SerialNumber, serial))
		}
		if sub.MinCntlid != lo || sub.MaxCntlid != hi {
			diff = append(diff, fmt.Sprintf("cntlid %d-%d, want %d-%d",
				sub.MinCntlid, sub.MaxCntlid, lo, hi))
		}
		if len(diff) > 0 {
			if busy := p.busyGatesOf(sub); len(busy) > 0 {
				noteRow(row, nqn, pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
					"to be made again (%s): gates %s hold IO",
					strings.Join(diff, "; "), strings.Join(busy, ", ")))
				p.waitIdleGates("remake/"+nqn, nqn)
				return nil, false
			}
			err := p.tgt.NvmfDeleteSubsystem(p.ctx, nqn)
			if err != nil && !tgt.IsNotFound(err) {
				noteFailed(row, nqn, fmt.Sprintf(
					"delete to make it again (%s): %v",
					strings.Join(diff, "; "), err))
				return nil, false
			}
			slog.WarnContext(p.ctx, msgSubsystemAgain,
				slog.String("nqn", nqn),
				slog.String("cause", strings.Join(diff, "; ")))
			p.probe.NoteSubsystem(nqn, nil)
			sub = nil
		}
	}
	if sub == nil {
		err := p.tgt.NvmfCreateSubsystem(p.ctx, tgt.NvmfCreateSubsystemParams{
			NQN: nqn, SerialNumber: serial, ModelNumber: model,
			MaxNamespaces: common.MaxNsCntPerSs, AnaReporting: true,
			MinCntlid: lo, MaxCntlid: hi,
		})
		if err != nil {
			noteFailed(row, nqn, fmt.Sprintf("create: %v", err))
			return nil, false
		}
		sub, err = p.probe.RefreshSubsystem(nqn)
		if err != nil || sub == nil {
			noteFailed(row, nqn, fmt.Sprintf("not listed after its create: %v",
				err))
			return nil, false
		}
	}
	return sub, true
}

// msgSubsystemAgain is the record of a subsystem deleted to be made again,
// with what differed as its cause.
const msgSubsystemAgain = "cn subsystem replaced"

// namespace is one namespace of step 4: its gate (ensureGate), with the
// lease group and term on the primary, then the namespace over it
// (ensureNamespace). It reports whether both stand.
func (p *pass) namespace(r nsRef, primary bool) bool {
	nsId := r.ns.GetNsId()
	gname := p.gateOf(r)
	td := tdOf(p.req, r.ns.GetTdId())
	if td == nil {
		p.rows.Gate(nsId).Err(gname, fmt.Sprintf(
			"namespace %d names volume "+common.IdKeyFmt+
				", which the request lacks", r.ns.GetNsIdx(), r.ns.GetTdId()))
		return false
	}
	spec := gateSpec{name: gname, numBlocks: td.GetSize() / common.BlockSize,
		uuid: r.ns.GetDevUuid(), lease: primary}
	if _, ok := p.ensureGate(p.rows.Gate(nsId), spec); !ok {
		return false
	}
	return p.ensureNamespace(p.rows.Namespace(nsId), r.nqn, gname,
		r.ns.GetNsIdx(), r.ns.GetDevUuid(), r.ns.GetDevNguid())
}

// nsResName is a namespace row's object name, as the reading writes it.
func nsResName(nqn string, nsid uint32) string {
	return fmt.Sprintf("%s nsid %d", nqn, nsid)
}

// ensureNamespace makes namespace nsid of subsystem nqn stand over gate,
// with its uuid, nguid and ANA group nsid; the add waits while a controller
// of this process reads the subsystem (nsChange): a pending row whose wait
// a read finds cleared once no such controller holds it (selfPathsHeld),
// or, when a call of that look or detach did not answer or did not end, a
// pending row the verdict names (rowRef.FailedPending). A namespace of that
// nsid over another bdev, or with another identity, is an error on row, not
// touched; over a gate the request dropped (droppedGate), which the sweep
// removes, it is a pending row whose wait a read finds cleared once the
// index is free.
func (p *pass) ensureNamespace(row rowRef, nqn, gate string, nsid uint32,
	uuid, nguid string) bool {
	resName := nsResName(nqn, nsid)
	sub, known := p.probe.Subsystem(nqn)
	if !known || sub == nil {
		return false
	}
	var cur *tgt.NvmfNamespace
	for i := range sub.Namespaces {
		if sub.Namespaces[i].Nsid == nsid {
			cur = &sub.Namespaces[i]
		}
	}
	if cur == nil {
		var err error
		if hold := p.nsChange(nqn, func() {
			_, err = p.tgt.NvmfSubsystemAddNs(p.ctx, tgt.NvmfSubsystemAddNsParams{
				NQN: nqn,
				Namespace: tgt.NvmfNamespaceParams{BdevName: gate, Nsid: nsid,
					UUID: uuid, Nguid: nguid, Anagrpid: nsid},
			})
		}); hold.why != "" {
			details := fmt.Sprintf("add over %s waits: %s", gate, hold.why)
			if hold.failed {
				row.FailedPending(resName, details)
				return false
			}
			// A controller holds the add: a read names the row once its
			// probe shows none (cnagent.md CN63), since nothing need bring
			// this pool a request when it goes, as when another pool's
			// pass detaches its clone source.
			row.Pending(resName, details)
			p.wait(fmt.Sprintf("selfpath/%s/%d", nqn, nsid), resName,
				"no controller of this node holds a namespace change of the "+
					"subsystem", func(rp *pass) bool {
					return !rp.selfPathsHeld(nqn)
				})
			return false
		}
		if err != nil {
			row.Failed(resName, fmt.Sprintf("add over %s: %v", gate, err))
			return false
		}
		if _, err := p.probe.RefreshSubsystem(nqn); err != nil {
			row.Failed(resName, fmt.Sprintf("not listed after its add: %v",
				err))
			return false
		}
		return true
	}
	if cur.BdevName != gate && p.droppedGate(cur.BdevName) {
		// A gate the request dropped still holds the index: the sweep
		// removes it (freeReusedIndexes could not in this pass), and a read
		// names this row once the index is free (cnagent.md CN63).
		old := cur.BdevName
		row.Pending(resName, fmt.Sprintf("nsid %d of %s is still %s, a "+
			"namespace the request dropped: its removal waits", nsid, nqn,
			old))
		p.wait(fmt.Sprintf("nsid/%s/%d", nqn, nsid), resName,
			"its index is free", func(rp *pass) bool {
				sub, known := rp.probe.Subsystem(nqn)
				return known && sub != nil && !hasNamespace(sub, nsid, old)
			})
		return false
	}
	if cur.BdevName != gate {
		row.Err(resName, fmt.Sprintf("nsid %d of %s is %s, want %s: not "+
			"touched", nsid, nqn, cur.BdevName, gate))
		return false
	}
	var bad []string
	if uuid != "" && cur.UUID != "" && !sameHex(cur.UUID, uuid) {
		bad = append(bad, "uuid "+cur.UUID)
	}
	if nguid != "" && cur.Nguid != "" && !sameHex(cur.Nguid, nguid) {
		bad = append(bad, "nguid "+cur.Nguid)
	}
	if cur.Anagrpid != 0 && cur.Anagrpid != nsid {
		bad = append(bad, fmt.Sprintf("anagrpid %d", cur.Anagrpid))
	}
	if len(bad) > 0 {
		row.Err(resName, fmt.Sprintf("namespace %d of %s has %s: not touched",
			nsid, nqn, strings.Join(bad, "; ")))
		return false
	}
	return true
}

// sameHex reports whether two UUIDs or NGUIDs have the same hex digits,
// case and dashes aside.
func sameHex(a, b string) bool {
	norm := func(s string) string {
		return strings.ToLower(strings.ReplaceAll(s, "-", ""))
	}
	return norm(a) == norm(b)
}

// ensureListener adds the agent's listener (--tr-*) to subsystem nqn when
// it has none there, with every ANA group inaccessible: the ANA steps
// (setAna, optimize) move the groups. A listing that did not answer adds
// nothing.
func (p *pass) ensureListener(row rowRef, nqn string) {
	ls, err := p.probe.Listeners(nqn)
	if err != nil {
		return
	}
	for _, l := range ls {
		if p.isOwnListener(l.Address) {
			return
		}
	}
	err = p.tgt.NvmfSubsystemAddListener(p.ctx, tgt.NvmfSubsystemAddListenerParams{
		NQN: nqn, ListenAddress: p.listenAddress(), AnaState: anaInaccessible,
	})
	if err != nil {
		noteFailed(row, nqn, fmt.Sprintf("listener: %v", err))
		return
	}
	p.probe.RefreshListeners(nqn)
}

// ensureHosts (cnagent.md CN33) makes the allowed hosts of subsystem nqn those
// of want: a missing host is added at once; an extra one is removed only once
// every gate of the subsystem is idle (a pending row otherwise), since a
// removal pauses the subsystem for the IO of its namespaces. A removal's wait
// for its controllers counts from *begin, the pass's first removal, so that
// the pass's removals together wait InCallPollBound in the call at most; a
// removal whose controllers outlive it is handed to a waiter, and its row
// reads pending while the waiter runs, in this pass and the next ones.
func (p *pass) ensureHosts(row rowRef, nqn string, want []string,
	begin *time.Time) {
	sub, known := p.probe.Subsystem(nqn)
	if !known || sub == nil {
		return
	}
	have := map[string]bool{}
	for _, h := range sub.Hosts {
		have[h.NQN] = true
	}
	wanted := map[string]bool{}
	changed := false
	for _, h := range want {
		wanted[h] = true
		if have[h] {
			continue
		}
		if err := p.tgt.NvmfSubsystemAddHost(p.ctx, nqn, h); err != nil {
			noteFailed(row, nqn, fmt.Sprintf("add host %s: %v", h, err))
			continue
		}
		changed = true
	}
	var extra []string
	for _, h := range sub.Hosts {
		if !wanted[h.NQN] {
			extra = append(extra, h.NQN)
		}
	}
	slices.Sort(extra)
	if len(extra) > 0 {
		if busy := p.busyGatesOf(sub); len(busy) > 0 {
			noteRow(row, nqn, pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
				"removal of hosts %s waits: gates %s hold IO",
				strings.Join(extra, ", "), strings.Join(busy, ", ")))
			p.waitIdleGates("hosts/"+nqn, nqn)
		} else {
			if begin.IsZero() {
				*begin = p.s.now()
			}
			p.removeHosts(row, nqn, extra, *begin)
			changed = true
		}
	}
	if changed {
		p.probe.RefreshSubsystem(nqn)
	}
	var waiting []string
	for _, h := range p.removalsWaiting(nqn) {
		if !wanted[h] {
			waiting = append(waiting, h)
		}
	}
	if len(waiting) > 0 {
		noteRow(row, nqn, pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
			"hosts %s are off the list; their controllers remain",
			strings.Join(waiting, ", ")))
	}
}

// removeHosts removes hosts from subsystem nqn's list, at once, each with
// nvmf_subsystem_remove_host (timeout common.RemoveHostTimeoutMs), then
// polls their controllers until none is left or InCallPollBound has passed
// since begin; a host whose controllers remain gets a waiter that polls on
// until common.BackgroundPollBound after begin. A host is never reported
// removed on a timeout: its row stays pending while its waiter runs. Past the
// waiter's bound nothing watches its controllers (cnagent.md CN33).
func (p *pass) removeHosts(row rowRef, nqn string, hosts []string,
	begin time.Time) {
	errs := make([]error, len(hosts))
	jobs := make([]func(), 0, len(hosts))
	for i, h := range hosts {
		jobs = append(jobs, func() { errs[i] = p.removeHost(nqn, h) })
	}
	parallel(jobs, passWidth)
	var left []string
	for i, h := range hosts {
		if errs[i] != nil {
			noteFailed(row, nqn, fmt.Sprintf("remove host %s: %v", h, errs[i]))
			continue
		}
		left = append(left, h)
	}
	if len(left) == 0 {
		return
	}
	p.pollInCall(begin, hostRemovalPeriod, func() bool {
		left = hostsWithCtrlrs(p.ctx, p.tgt, nqn, left)
		return len(left) == 0
	})
	for _, h := range left {
		p.spawnRemovalWaiter(nqn, h, begin)
	}
}

// removeHost is one host's nvmf_subsystem_remove_host. A timeout is no
// error: the host is off the list and its controllers are polled. A
// subsystem gone is no error either. Any other answer leaves the list
// unknown: it is read again, and the host off it is no error.
func (p *pass) removeHost(nqn, host string) error {
	err := p.tgt.NvmfSubsystemRemoveHost(p.ctx, tgt.NvmfSubsystemRemoveHostParams{
		NQN: nqn, Host: host, TimeoutMs: common.RemoveHostTimeoutMs,
	})
	switch {
	case err == nil, tgt.IsRemoveHostTimeout(err),
		tgt.IsErrno(err, syscall.ETIMEDOUT), tgt.IsNotFound(err):
		return nil
	}
	sub, rerr := p.tgt.GetSubsystem(p.ctx, nqn)
	if rerr != nil {
		return err
	}
	if sub == nil || !slices.ContainsFunc(sub.Hosts, func(h tgt.NvmfHost) bool {
		return h.NQN == host
	}) {
		return nil
	}
	return err
}

// hostsWithCtrlrs are the hosts that still have a controller connected to
// subsystem nqn: all of them when the controllers' listing does not answer,
// none once the subsystem is gone.
func hostsWithCtrlrs(ctx context.Context, c *tgt.Client, nqn string,
	hosts []string) []string {
	ctrls, err := c.NvmfSubsystemGetControllers(ctx, nqn)
	if err != nil {
		if tgt.IsNotFound(err) {
			return nil
		}
		return hosts
	}
	var out []string
	for _, h := range hosts {
		if slices.ContainsFunc(ctrls, func(c tgt.NvmfController) bool {
			return c.Hostnqn == h
		}) {
			out = append(out, h)
		}
	}
	return out
}

// spawnRemovalWaiter hands the rest of a host removal's wait to a waiter of
// the subsystem and host (waitKeyRemoveHost): it polls the host's
// controllers until none is left or common.BackgroundPollBound has passed
// since begin. Its commit, under the cntlr's locks and only while the held
// request still names the subsystem without the host, logs the outcome; the
// removal itself is done, so the waiter's running is what the rows read
// (removalsWaiting), and a waiter that ends at its bound leaves the row to
// read as the list does (cnagent.md CN33, Known limits).
func (p *pass) spawnRemovalWaiter(nqn, host string, begin time.Time) {
	c := p.tgt
	p.s.spawnWaiter(waitJob{
		key:   waitKeyRemoveHost(nqn, host),
		cntlr: p.key,
		until: begin.Add(common.BackgroundPollBound),
		every: hostRemovalPeriod,
		poll: func(ctx context.Context) bool {
			return len(hostsWithCtrlrs(ctx, c, nqn, []string{host})) == 0
		},
		settle: func(np *pass, done bool) bool {
			ss := np.req.GetNqnToSubsystem()[nqn]
			if ss == nil || slices.Contains(ss.GetAllowedHosts(), host) {
				return false
			}
			if done {
				slog.InfoContext(np.ctx, msgHostRemoved,
					slog.String("nqn", nqn), slog.String("host", host))
				return false
			}
			slog.WarnContext(np.ctx, msgHostCtrlrsRemain,
				slog.String("nqn", nqn), slog.String("host", host),
				slog.Duration("waited", common.BackgroundPollBound))
			return false
		},
	})
}

// The records of a host removal's waiter.
const (
	msgHostRemoved      = "cn host removed"
	msgHostCtrlrsRemain = "cn host's controllers remain"
)

// removalsWaiting are the hosts of subsystem nqn whose removal's waiter
// runs, sorted: their controllers remain, and the subsystem's row reads
// pending while they do.
func (p *pass) removalsWaiting(nqn string) []string {
	prefix := bgName(p.key, "wait/"+waitKeyRemoveHost(nqn, ""))
	var out []string
	for _, name := range p.s.bg.names(prefix) {
		out = append(out, strings.TrimPrefix(name, prefix))
	}
	return out
}

// waitIdleGates records the wait of subsystem nqn's row on its gates
// (cnagent.md CN63): a removal of its hosts, or its remake, waits while a
// gate of it holds IO. A read finds it cleared once its listing of the
// subsystems answers and the subsystem is not listed, or none of its gates
// holds IO by the read's listing of the gates (busyGatesOf).
func (p *pass) waitIdleGates(key, nqn string) {
	p.wait(key, nqn, "no gate of the subsystem holds IO",
		func(rp *pass) bool {
			sub, known := rp.probe.Subsystem(nqn)
			return known && (sub == nil || len(rp.busyGatesOf(sub)) == 0)
		})
}

// busyGatesOf are the gates of a subsystem's namespaces that hold IO
// (gateIdle), sorted.
func (p *pass) busyGatesOf(sub *tgt.NvmfSubsystem) []string {
	var out []string
	for _, ns := range sub.Namespaces {
		if !p.gateIdle(ns.BdevName) {
			out = append(out, ns.BdevName)
		}
	}
	slices.Sort(out)
	return out
}

// setAna sets the ANA state of each namespace's group at the agent's
// listener of its subsystem (anaOptimized, anaInaccessible), as it differs.
func (p *pass) setAna(refs []nsRef, state string) { p.setAnaOf(refs, state) }

// setAnaOf is setAna; it answers the groups it moved, "<nqn>/<group>". A
// group with no listener of the agent, or whose listeners' listing did not
// answer, is not moved. A move that fails is the namespace's row: an error
// when the state wanted is optimized; OK with RES_REASON_DIFFERS otherwise,
// a state a converge rewrites that leaves no primary without its path.
func (p *pass) setAnaOf(refs []nsRef, state string) []string {
	var moved []string
	touched := map[string]bool{}
	for _, r := range refs {
		idx := r.ns.GetNsIdx()
		cur, listener, err := p.anaGroupState(r.nqn, idx)
		if err != nil || !listener || cur == state {
			continue
		}
		err = p.tgt.NvmfSubsystemListenerSetAnaState(p.ctx,
			tgt.NvmfSubsystemListenerSetAnaStateParams{NQN: r.nqn,
				ListenAddress: p.listenAddress(), AnaState: state,
				Anagrpid: idx})
		touched[r.nqn] = true
		if err != nil {
			row := p.rows.Namespace(r.ns.GetNsId())
			details := fmt.Sprintf("ANA group %d %s, want %s: %v", idx, cur,
				state, err)
			if state == anaOptimized {
				row.Failed(nsResName(r.nqn, idx), details)
			} else {
				row.OkReason(nsResName(r.nqn, idx), details,
					pb.ResReason_RES_REASON_DIFFERS)
			}
			continue
		}
		moved = append(moved, fmt.Sprintf("%s/%d", r.nqn, idx))
	}
	for _, nqn := range slices.Sorted(maps.Keys(touched)) {
		p.probe.RefreshListeners(nqn)
	}
	return moved
}

// anaGroupState is the state of ANA group grp at the agent's listener of
// subsystem nqn: listener false when the agent's listener is not there, ""
// when the group is not listed; err when the listeners' listing did not
// answer.
func (p *pass) anaGroupState(nqn string, grp uint32) (state string,
	listener bool, err error) {
	ls, err := p.probe.Listeners(nqn)
	if err != nil {
		return "", false, err
	}
	for _, l := range ls {
		if !p.isOwnListener(l.Address) {
			continue
		}
		for _, a := range l.AnaStates {
			if a.AnaGroup == grp {
				return a.AnaState, true, nil
			}
		}
		return "", true, nil
	}
	return "", false, nil
}

// parkGates (cnagent.md CN41) is the park of the parked ready namespaces
// (pass.parked) on a primary, before step 12: their groups inaccessible first
// (as the driver set them after step 4), so that the target fails new IO, then
// each gate in fail_all with ANA Inaccessible for the IO already past it, then
// drained (a suspend of parkDrainMs with action resume, then a resume), so
// that the writes in flight end before the park is reported; a drained gate's
// namespace is recorded in cntlrState.drained at the request's revision, which
// the reading turns into parked_drained. A gate with no base, or suspended,
// has nothing in flight: it counts as drained once in fail_all. A gate this
// agent drained under an earlier request, in fail_all since, is recorded at
// the request's revision with no drain again. A drain that does not end is a
// pending row, and the next pass drains again.
func (p *pass) parkGates() {
	rev := p.req.GetRevision()
	p.setAna(p.parked, anaInaccessible)
	for _, r := range p.parked {
		nsId := r.ns.GetNsId()
		gname := p.gateOf(r)
		row := p.rows.Gate(nsId)
		g, err := p.probe.RefreshGate(gname)
		if err != nil || g == nil {
			row.Failed(gname, fmt.Sprintf("park: not listed: %v", err))
			continue
		}
		if parkedMode(g) && p.st.drained[nsId] != 0 {
			p.st.drained[nsId] = rev
			continue
		}
		if !parkedMode(g) {
			if err := p.setGateMode(gname, tgt.GateModeFailAll); err != nil {
				row.Failed(gname, fmt.Sprintf("park: mode fail_all: %v", err))
				continue
			}
			if g, err = p.probe.RefreshGate(gname); err != nil || g == nil {
				row.Failed(gname, fmt.Sprintf("park: not listed: %v", err))
				continue
			}
		}
		switch g.State {
		case tgt.GateNoBase, tgt.GateSuspended:
		case tgt.GateActive, tgt.GateHeld:
			if g.Base == nil {
				break
			}
			if _, err := p.tgt.DnvGateSuspend(p.ctx, tgt.DnvGateSuspendParams{
				Name: gname, DeadlineMs: parkDrainMs,
				Action: tgt.GateActionResume,
			}); err != nil {
				p.probe.RefreshGate(gname)
				row.FailedPending(gname, fmt.Sprintf("parked, mode fail_all; "+
					"the drain of the IO in flight did not end: %v", err))
				continue
			}
			if _, err := p.tgt.DnvGateResume(p.ctx, tgt.DnvGateResumeParams{
				Name: gname}); err != nil {
				row.Failed(gname, fmt.Sprintf("parked and drained; resume: %v",
					err))
			}
			p.probe.RefreshGate(gname)
		default:
			row.Pending(gname, fmt.Sprintf("parked, mode fail_all; the drain "+
				"waits: state %s", g.State))
			p.waitGate("park/"+gname, gname, g.State)
			continue
		}
		p.st.drained[nsId] = rev
	}
}

// parkedMode reports whether a gate fails every IO by the agent's own
// mode, not by a hold's deadline, which a resume ends.
func parkedMode(g *tgt.GateStatus) bool {
	return g.Mode.Mode == tgt.GateModeFailAll && g.Mode.By != tgt.GateModeByDeadline
}

// optimize is step 14 (cnagent.md CN51): the listener optimized for every
// namespace whose gate has its base (pass.attached) and that is not parked.
// serve.go runs it once the term is served, in every pass after. A pass that
// did not run step 12 (a waiter's commit: pass.attached nil) takes the
// namespaces whose gate the node lists active on a base in a mode that passes
// IO, and on the primary with the term's lease not lost (attachedOnNode). The
// transfers' groups go optimized with them (optimizeTransfers), and the
// timeline's ana_optimized names every group the step moved, the transfers'
// too: a pool whose namespaces are all parked serves its transfers alone.
func (p *pass) optimize() {
	refs := p.attached
	if refs == nil {
		refs = p.attachedOnNode()
	}
	var want []nsRef
	for _, r := range refs {
		if !p.parkedNs(r.ns) {
			want = append(want, r)
		}
	}
	moved := p.setAnaOf(want, anaOptimized)
	moved = append(moved, p.optimizeTransfers()...)
	if len(moved) > 0 {
		p.event("ana_optimized", slog.Any("groups", moved))
	}
}

// attachedOnNode are the request's namespaces, of the subsystems this
// cntlr builds, whose gate the probe lists active on a base, in mode pass
// or fail_writes, following the term's lease (not lost) on a primary.
func (p *pass) attachedOnNode() []nsRef {
	group, term := p.leaseGroup(), p.req.GetTerm()
	var out []nsRef
	for _, r := range nsRefs(p.req) {
		if owner, _ := p.nqnOwner(r.nqn); owner != p.key {
			continue
		}
		g, _ := p.probe.Gate(p.gateOf(r))
		if g == nil || g.State != tgt.GateActive || g.Base == nil ||
			(g.Mode.Mode != tgt.GateModePass &&
				g.Mode.Mode != tgt.GateModeFailWrites) {
			continue
		}
		if p.primary && (g.Lease == nil || g.Lease.Group != group ||
			g.Lease.Term != term || g.Lease.Lost) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// deleteSubsystem deletes a host-facing or transfer subsystem once every
// gate of it is idle; it reports whether the subsystem is gone. A listing
// that did not answer deletes nothing. The delete raises no namespace-change
// notice: SPDK disconnects every controller of the subsystem before it drops
// its namespaces (SPDK v26.09 lib/nvmf/subsystem.c:564-577), so a controller
// of this process that reads it only loses that path (cnagent.md CN16).
func (p *pass) deleteSubsystem(nqn string) bool {
	sub, known := p.probe.Subsystem(nqn)
	if !known {
		return false
	}
	if sub == nil {
		return true
	}
	for _, ns := range sub.Namespaces {
		if _, err := p.probe.RefreshGate(ns.BdevName); err != nil {
			p.subsystemNote(nqn, pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
				"delete waits: gate %s not listed: %v", ns.BdevName, err))
			return false
		}
	}
	if busy := p.busyGatesOf(sub); len(busy) > 0 {
		p.subsystemNote(nqn, pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
			"delete waits: gates %s hold IO", strings.Join(busy, ", ")))
		return false
	}
	if err := p.tgt.NvmfDeleteSubsystem(p.ctx, nqn); err != nil &&
		!tgt.IsNotFound(err) {
		p.subsystemNote(nqn, pb.ResStatus_RES_STATUS_ERROR,
			fmt.Sprintf("delete: %v", err))
		return false
	}
	p.probe.NoteSubsystem(nqn, nil)
	return true
}

// removeNamespacesOf removes the namespaces over a gate from their
// subsystems once the gate holds no IO; it reports whether none is left.
// A listing that did not answer removes nothing. A transfer subsystem of
// this cluster is never left without its namespace: one that no held
// request wants is deleted whole instead, past its own grace
// (deleteSubsystem, which raises no namespace-change notice), and one still
// wanted keeps the gate. Any other namespace is removed only once no
// controller of this process reads its subsystem (nsChange; cnagent.md
// CN16).
func (p *pass) removeNamespacesOf(gate string) bool {
	nqns, err := p.probe.SubsystemNqns()
	if err != nil {
		return false
	}
	for _, nqn := range nqns {
		sub, _ := p.probe.Subsystem(nqn)
		if sub == nil {
			continue
		}
		for _, ns := range sub.Namespaces {
			if ns.BdevName != gate {
				continue
			}
			if _, err := p.probe.RefreshGate(gate); err != nil ||
				!p.gateIdle(gate) {
				p.gateNote(gate, pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
					"namespace %d of %s kept: the gate holds IO", ns.Nsid, nqn))
				return false
			}
			if p.xferSubsystem(nqn) {
				if why := p.xferSubsystemGoes(nqn); why != "" {
					p.gateNote(gate, pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
						"namespace %d of %s kept: %s", ns.Nsid, nqn, why))
					return false
				}
				if !p.deleteSubsystem(nqn) {
					return false
				}
				break
			}
			var err error
			if hold := p.nsChange(nqn, func() {
				err = p.tgt.NvmfSubsystemRemoveNs(p.ctx, nqn, ns.Nsid)
			}); hold.why != "" {
				// The gate stays a leftover of the verdict, which names it
				// in every pass, whatever holds the removal.
				p.gateNote(gate, pb.ResStatus_RES_STATUS_PENDING, fmt.Sprintf(
					"namespace %d of %s kept: %s", ns.Nsid, nqn, hold.why))
				return false
			}
			fresh, rerr := p.probe.RefreshSubsystem(nqn)
			if err != nil && (rerr != nil || fresh != nil &&
				hasNamespace(fresh, ns.Nsid, gate)) {
				p.gateNote(gate, pb.ResStatus_RES_STATUS_ERROR, fmt.Sprintf(
					"remove namespace %d of %s: %v", ns.Nsid, nqn, err))
				return false
			}
		}
	}
	return true
}

// xferSubsystem reports whether nqn is a transfer subsystem of this
// cluster (common.ParseNqn, kind common.NqnKindXfer).
func (p *pass) xferSubsystem(nqn string) bool {
	parts, ok := common.ParseNqn(nqn)
	return ok && parts.Kind == common.NqnKindXfer && len(parts.Ids) > 0 &&
		parts.Ids[0] == p.ids.c
}

// xferSubsystemGoes is why transfer subsystem nqn is not deleted whole now,
// "" when it is: a held request of the node wants it, or its own grace has
// not passed and no syncup dropped it (CnAgentServer.pastGrace, which
// records a first sighting).
func (p *pass) xferSubsystemGoes(nqn string) string {
	if _, wanted := p.s.wantedByAll(p.ids.c, p.ids.cn)[nqn]; wanted {
		return "a held request wants the transfer subsystem, whose namespace " +
			"never goes alone"
	}
	if !p.s.pastGrace(nqn) {
		return "the transfer subsystem goes whole, once its grace has passed"
	}
	return ""
}

// nsChange runs change, an add or a removal of a namespace of subsystem
// nqn, once no controller of this process can read nqn through this node's
// own listener, and answers the zero nsHold once it ran, else why the change
// waits (cnagent.md CN16). A namespace change makes the target send each
// controller of the subsystem a namespace-change notice, and SPDK's host
// answers that notice with a Get Log Page it waits for by polling its admin
// queue on the reactor, up to the admin timeout of 30 s (SPDK v26.09
// lib/nvme/nvme_ctrlr.c:3638, lib/nvme/nvme_internal.h:190): a host of this
// process waits there for its own target, which runs on that reactor and
// never answers, so the node stops for 30 s and the lease of every term it
// serves is lost. Such a controller's paths into nqn that can be connected
// are detached first, and the change waits until both sides list them gone
// (dropSelfPaths). The node's selfPathMu, which an attach of a path to this
// node's own listener takes too (cloneAttach), is held from the look to the
// change, so that no such path comes back in between.
func (p *pass) nsChange(nqn string, change func()) nsHold {
	p.s.selfPathMu.Lock()
	defer p.s.selfPathMu.Unlock()
	if hold := p.dropSelfPaths(nqn); hold.why != "" {
		return hold
	}
	change()
	return nsHold{}
}

// nsHold is why a namespace change waits (nsChange, dropSelfPaths), the
// zero value when nothing holds it. failed says that a call of the look or
// of the detach did not answer or did not end — a listing, a path's detach,
// the wait for the paths to go stopped at its bound — whose outcome only a
// later converge's call learns; else a controller holds the change: one
// selfPathHolder keeps, a clone source of the pass's pool whose namespace
// bdev a member view or an lvol of the node reads, or one whose detach
// found the node's cloneSrcMu held and sent nothing (cloneSrcBusy). A read
// tests these on its probe (selfPathsHeld).
type nsHold struct {
	why    string
	failed bool
}

// nsFailed is the nsHold of a call that did not answer or did not end.
func nsFailed(format string, args ...any) nsHold {
	return nsHold{why: fmt.Sprintf(format, args...), failed: true}
}

// selfPath is a controller of this process whose paths read a subsystem
// through this node's own listener: the controller's name, those paths,
// their host NQNs, and whole: every path of the controller is one of them,
// so that their detach is the controller's.
type selfPath struct {
	name  string
	trids []tgt.NvmeTrid
	hosts []string
	whole bool
}

// selfPathsInto are the controllers of ctrls with a path, active or
// alternate, into subsystem nqn at this node's own listener (isOwnTrid)
// whose host open admits (selfPathsOpen).
func (p *pass) selfPathsInto(ctrls []tgt.NvmeController, nqn string,
	open func(host string) bool) []selfPath {
	var out []selfPath
	for _, c := range ctrls {
		sp := selfPath{name: c.Name}
		all := 0
		for _, x := range c.Ctrlrs {
			for _, trid := range append([]tgt.NvmeTrid{x.Trid}, x.AlternateTrids...) {
				all++
				if trid.Subnqn != nqn || !p.isOwnTrid(trid) || !open(x.Host.NQN) {
					continue
				}
				sp.trids = append(sp.trids, trid)
				if !slices.Contains(sp.hosts, x.Host.NQN) {
					sp.hosts = append(sp.hosts, x.Host.NQN)
				}
			}
		}
		if len(sp.trids) > 0 {
			sp.whole = len(sp.trids) == all
			out = append(out, sp)
		}
	}
	return out
}

// isOwnTrid reports whether a controller's path goes to this agent's
// listener: its transport, address and port.
func (p *pass) isOwnTrid(trid tgt.NvmeTrid) bool {
	return p.isOwnListener(tgt.ListenAddress{Trtype: trid.Trtype,
		Traddr: trid.Traddr, Trsvcid: trid.Trsvcid})
}

// selfPathsOpen reads subsystem nqn afresh and answers which hosts' paths
// at this node's own listener can be connected to it (selfPathsOpenOf),
// else why that is not known (a listing that did not answer). The listener
// and the hosts of a subsystem are added by the pass of its cntlr alone,
// after its namespaces, so what the answer leaves out stays so until the
// change is made.
func (p *pass) selfPathsOpen(nqn string) (func(host string) bool, string) {
	sub, err := p.tgt.GetSubsystem(p.ctx, nqn)
	if err != nil {
		return nil, fmt.Sprintf("the subsystem's listing did not answer: %v", err)
	}
	if sub == nil || !slices.ContainsFunc(sub.ListenAddresses, p.isOwnListener) {
		return p.selfPathsOpenOf(sub, nil), ""
	}
	ctrls, err := p.tgt.NvmfSubsystemGetControllers(p.ctx, nqn)
	if err != nil {
		return nil, fmt.Sprintf("the subsystem's controllers did not list: %v",
			err)
	}
	return p.selfPathsOpenOf(sub, ctrls), ""
}

// selfPathsOpenOf answers which hosts' paths at this node's own listener
// can be connected to subsystem sub, as listed with its controllers ctrls.
// None can while sub is not listed or has no listener at this agent's
// address: the target refuses a connect there, and a transfer gets that
// listener only once its namespace stands (CN17), so that a path that
// reconnects to a transfer subsystem made again is no reader of its
// namespace's add. Else a host can that sub admits (any host, or one of its
// list) or that ctrls lists a controller of (a host taken off the list
// whose controllers remain).
func (p *pass) selfPathsOpenOf(sub *tgt.NvmfSubsystem,
	ctrls []tgt.NvmfController) func(host string) bool {
	if sub == nil || !slices.ContainsFunc(sub.ListenAddresses, p.isOwnListener) {
		return func(string) bool { return false }
	}
	return func(host string) bool {
		return sub.AllowAnyHost ||
			slices.ContainsFunc(sub.Hosts, func(h tgt.NvmfHost) bool {
				return h.NQN == host
			}) ||
			slices.ContainsFunc(ctrls, func(c tgt.NvmfController) bool {
				return c.Hostnqn == host
			})
	}
}

// ownCloneSrc reports whether controller name is a clone source of the
// pass's own pool on this node, by its name (common.ParseObjName).
func (p *pass) ownCloneSrc(name string) bool {
	n, ok := common.ParseObjName(name)
	if !ok || n.Kind != common.ObjKindCnCloneSrc || n.ClusterId != p.ids.c ||
		n.NodeId != p.ids.cn {
		return false
	}
	sp, _ := n.SpId()
	return sp == p.ids.sp
}

// dropSelfPaths detaches every path of a controller of this process into
// subsystem nqn at this node's own listener that can be connected
// (selfPathsInto, selfPathsOpen), and waits (pollGone) until the
// controllers' listing shows none and the subsystem lists no controller of
// their hosts; it answers the zero nsHold then, else why a namespace change
// of nqn waits. A controller whose every path is such a path is detached
// whole, and only a clone source's (kind c7) of the pass's own pool, once
// nothing of the node reads its namespace bdev (cloneSrcDetach): a reader
// keeps the change waiting, as does a controller of another pool or of any
// other kind (selfPathHolder), which is looked for before any detach and
// never touched. Its caller holds selfPathMu.
func (p *pass) dropSelfPaths(nqn string) nsHold {
	ctrls, err := p.tgt.BdevNvmeGetControllers(p.ctx, "")
	if err != nil {
		return nsFailed("the controllers' listing did not answer: %v", err)
	}
	all := func(string) bool { return true }
	if len(p.selfPathsInto(ctrls, nqn, all)) == 0 {
		return nsHold{}
	}
	open, why := p.selfPathsOpen(nqn)
	if why != "" {
		return nsHold{why: why, failed: true}
	}
	selfs := p.selfPathsInto(ctrls, nqn, open)
	if len(selfs) == 0 {
		return nsHold{}
	}
	for _, sp := range selfs {
		if why := p.selfPathHolder(sp); why != "" {
			return nsHold{why: why}
		}
	}
	var hosts []string
	for _, sp := range selfs {
		hosts = append(hosts, sp.hosts...)
		if sp.whole {
			const whole = "controller %s of this node, which reads the " +
				"subsystem through this node's own listener alone, is not " +
				"detached"
			switch reader, gone := p.cloneSrcDetach(sp.name, false); {
			case gone:
			case reader == ListingBdevs || reader == ListingViews:
				return nsFailed(whole+": %s did not answer", sp.name, reader)
			case reader == cloneSrcBusy:
				return nsHold{why: fmt.Sprintf(whole+" yet: %s", sp.name, reader)}
			case reader != "":
				return nsHold{why: fmt.Sprintf("controller %s of this node reads "+
					"the subsystem through this node's own listener alone, and "+
					"%s reads that controller", sp.name, reader)}
			default:
				return nsFailed(whole+" yet", sp.name)
			}
			continue
		}
		for _, trid := range sp.trids {
			err := p.tgt.BdevNvmeDetachController(p.ctx,
				tgt.BdevNvmeDetachControllerParams{Name: sp.name,
					Trtype: trid.Trtype, Adrfam: trid.Adrfam,
					Traddr: trid.Traddr, Trsvcid: trid.Trsvcid,
					Subnqn: trid.Subnqn})
			if err != nil && !tgt.IsNotFound(err) &&
				!tgt.IsErrno(err, syscall.ENXIO) {
				return nsFailed("the path of controller %s to this node's own "+
					"listener is not detached: %v", sp.name, err)
			}
		}
	}
	slices.Sort(hosts)
	hosts = slices.Compact(hosts)
	gone := p.pollGone(func() (bool, error) {
		ctrls, err := p.tgt.BdevNvmeGetControllers(p.ctx, "")
		if err != nil {
			return false, err
		}
		return len(p.selfPathsInto(ctrls, nqn, open)) == 0 &&
			len(hostsWithCtrlrs(p.ctx, p.tgt, nqn, hosts)) == 0, nil
	})
	for _, sp := range selfs {
		p.probe.RefreshCtrlr(sp.name)
	}
	if !gone {
		return nsFailed("the paths of this node's controllers into the " +
			"subsystem are not gone yet")
	}
	slog.InfoContext(p.ctx, msgSelfPathsDropped, slog.String("nqn", nqn),
		slog.Any("ctrlrs", selfPathNames(selfs)))
	return nsHold{}
}

// selfPathHolder is why controller sp, a controller of this process with a
// path into a subsystem at this node's own listener (selfPathsInto), holds
// a namespace change of that subsystem with no call that could end it, ""
// when the change may detach what of it reads the subsystem: a controller
// whose every path is such a path is kept unless it is a clone source (kind
// c7) of the pass's own pool, since another pool's pass may open an esnap
// clone over its bdev between a look and a detach (volCloneLvol,
// volCloneParent), and a controller of any other kind is never touched.
func (p *pass) selfPathHolder(sp selfPath) string {
	switch {
	case !sp.whole:
		return ""
	case !isCloneSrcCtrlr(sp.name):
		return fmt.Sprintf("controller %s of this node reads the subsystem "+
			"through this node's own listener alone: not touched", sp.name)
	case !p.ownCloneSrc(sp.name):
		return fmt.Sprintf("controller %s of another pool of this node reads "+
			"the subsystem through this node's own listener alone: not "+
			"detached outside that pool's pass", sp.name)
	}
	return ""
}

// selfPathsHeld is a read's test of the wait of a namespace add that a
// controller held (ensureNamespace, cnagent.md CN63), on the read's probe
// alone: whether a controller with a path into subsystem nqn at this node's
// own listener that can be connected still holds the change, by the rules
// dropSelfPaths decides by: a controller selfPathHolder keeps, or a clone
// source of the pass's pool that reads the subsystem through those paths
// alone and whose namespace bdev a member view or an lvol of the node reads
// (cloneSourceReaderIn). A listing that did not answer holds it. The probe
// lists no subsystem's controllers, so a host taken off the subsystem's
// list whose controllers remain counts for the converge alone: the read
// then names the wait, and the converge waits again until the removal of
// those controllers ends (CN33). A store load that holds a clone source's
// detach (cloneSrcBusy) shows in no listing: the read names the wait, and
// the next converge tries the detach again.
func (p *pass) selfPathsHeld(nqn string) bool {
	names, err := p.probe.CtrlrNames()
	if err != nil {
		return true
	}
	ctrls := make([]tgt.NvmeController, 0, len(names))
	for _, name := range names {
		c, known := p.probe.Ctrlr(name)
		if !known {
			return true
		}
		if c != nil {
			ctrls = append(ctrls, *c)
		}
	}
	sub, known := p.probe.Subsystem(nqn)
	if !known {
		return true
	}
	for _, sp := range p.selfPathsInto(ctrls, nqn, p.selfPathsOpenOf(sub, nil)) {
		if p.selfPathHolder(sp) != "" {
			return true
		}
		if !sp.whole {
			continue
		}
		bdevs, err := p.probeBdevs()
		if err != nil || p.cloneSourceReaderIn(sp.name, false, bdevs,
			false) != "" {
			return true
		}
	}
	return false
}

// msgSelfPathsDropped is the record of the paths of this node's own
// controllers into a subsystem of this process, detached before a namespace
// change of it.
const msgSelfPathsDropped = "cn self paths detached before a namespace change"

// selfPathNames are the controllers' names, in order.
func selfPathNames(selfs []selfPath) []string {
	out := make([]string, 0, len(selfs))
	for _, sp := range selfs {
		out = append(out, sp.name)
	}
	return out
}

// subsystemNote writes a condition of subsystem nqn on its row, a
// host-facing or a transfer subsystem's of the request; one the request
// does not name (a sweep's) is only logged.
func (p *pass) subsystemNote(nqn string, status pb.ResStatus, details string) {
	if ss := p.req.GetNqnToSubsystem()[nqn]; ss != nil {
		noteRow(p.rows.Subsystem(ss.GetSsId()), nqn, status, details)
		return
	}
	for _, x := range p.req.GetXferList() {
		if p.nf.XferNqn(p.ids.c, p.ids.sp, x.GetXferId()) == nqn {
			noteRow(p.rows.XferSubsystem(x.GetXferId()), nqn, status, details)
			return
		}
	}
	slog.InfoContext(p.ctx, msgHostSideWaits, slog.String("nqn", nqn),
		slog.String("status", status.String()), slog.String("details", details))
}

// msgHostSideWaits is the record of a condition of an object the request
// does not name, which has no row.
const msgHostSideWaits = "cn host side object waits"

// nsParked is the park of a namespace by the request's records alone, the
// rule GetCnStore's summary, the agent fake and the gateway's restore check
// take: its suspended flag, or a transfer with auto_suspend
// naming it (the transfer reads a volume no host writes), unless a clone
// with auto_resume fills its volume (the destination serves while its clone
// hydrates). A clone latched for deletion, which the request keeps until its
// record goes (CN52), fills nothing: it unparks nothing. Every other clone
// with auto_resume fills its volume here, parented or not: a start the node
// shows before the record carries it, and a refusal, are the destination's
// listings, which no record carries. A pass parks by parkedNs, which parks
// more: only a clone whose copy started and that the pass does not refuse
// unparks (cnagent.md CN41).
func nsParked(req *pb.SyncupCntlrRequest, ns *pb.Namespace) bool {
	return nsParkedBy(req, ns, nil)
}

// parkedNs is whether the pass keeps a namespace parked (cnagent.md CN41):
// nsParked, where a clone with auto_resume unparks its destination only
// once it fills it (cloneUnparks).
func (p *pass) parkedNs(ns *pb.Namespace) bool {
	return nsParkedBy(p.req, ns, p.cloneUnparks)
}

// cloneUnparks reports whether clone c's auto_resume takes its destination
// out of the park in this pass: its copy started, by its record (parented)
// or on the node (every slice's lvol an esnap clone of the source,
// cloneLvolsParented, as CloneInfo.parented reports it), and the pass does
// not refuse it (pass.cloneRefused, cloneRefusal). A clone not started keeps
// the park: the primary may yet refuse it, and until its lvols read the
// source the volume serves only what it holds; a refused clone fills nothing
// (cnagent.md CN14). The pass decides on its listings as they stand when
// asked: a converge parks a refused clone's destination in the pass that
// finds the refusal, and unparks a clone's in the pass whose volumes step
// gives its lvols their source.
func (p *pass) cloneUnparks(c *pb.Clone) bool {
	if c.GetParented() {
		return true
	}
	if p.cloneRefused[c.GetCloneId()] != "" {
		return false
	}
	td := tdOf(p.req, c.GetDstTdId())
	return td != nil && p.cloneLvolsParented(td.GetTdId()) &&
		p.cloneRefusal(c, td) == ""
}

// nsParkedBy is nsParked where a clone with auto_resume, not latched for
// deletion, unparks its destination only when unparks says so; nil unparks
// every such clone.
func nsParkedBy(req *pb.SyncupCntlrRequest, ns *pb.Namespace,
	unparks func(*pb.Clone) bool) bool {
	for _, c := range req.GetCloneList() {
		if c.GetAutoResume() && !c.GetDeleting() &&
			c.GetDstTdId() == ns.GetTdId() && (unparks == nil || unparks(c)) {
			return false
		}
	}
	if ns.GetSuspended() {
		return true
	}
	for _, xfer := range req.GetXferList() {
		if !xfer.GetAutoSuspend() || xfer.GetOriNsIdx() != ns.GetNsIdx() {
			continue
		}
		for _, other := range req.GetNqnToSubsystem()[xfer.GetOriNqn()].
			GetNsList() {
			if other.GetNsId() == ns.GetNsId() {
				return true
			}
		}
	}
	return false
}
