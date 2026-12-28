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
// nguid), the listener at the agent's address with every group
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
// with its uuid, nguid and ANA group nsid. A namespace of that nsid over
// another bdev, or with another identity, is an error on row, not touched.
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
		_, err := p.tgt.NvmfSubsystemAddNs(p.ctx, tgt.NvmfSubsystemAddNsParams{
			NQN: nqn,
			Namespace: tgt.NvmfNamespaceParams{BdevName: gate, Nsid: nsid,
				UUID: uuid, Nguid: nguid, Anagrpid: nsid},
		})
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
			continue
		}
		p.st.drained[nsId] = rev
	}
}

// parkedMode reports whether a gate fails every IO by the agent's own
// mode, not by a hold's deadline, which a resume ends.
func parkedMode(g *tgt.GateStatus) bool {
	return g.Mode.Mode == tgt.GateModeFailAll && g.Mode.By != gateModeByDeadline
}

// gateModeByDeadline is GateMode.By of a mode a hold's deadline set.
const gateModeByDeadline = "hold_deadline"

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
		if !nsParked(p.req, r.ns) {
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
// that did not answer deletes nothing.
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
// A listing that did not answer removes nothing.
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
			err := p.tgt.NvmfSubsystemRemoveNs(p.ctx, nqn, ns.Nsid)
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

// nsParked is whether the request keeps a namespace parked, the effective
// park the gateway's restore check and bitmap read take too: its suspended
// flag, or a transfer with auto_suspend naming it (the transfer reads a
// volume no host writes), unless a clone with auto_resume fills its volume
// (the destination serves while its clone hydrates).
func nsParked(req *pb.SyncupCntlrRequest, ns *pb.Namespace) bool {
	for _, c := range req.GetCloneList() {
		if c.GetAutoResume() && c.GetDstTdId() == ns.GetTdId() {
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
