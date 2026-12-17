# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""dnvlab: the lab that plays dnv's agents and worker over JSON-RPC on the lane.

Importing the package puts <root>/python (dnv_rpc.py, dnv_lane.py) and
<root>/mirror/test/harness (common.py, spdk_proc.py, agent.py, checker.py, test_nvmf.py) on
sys.path, as python/dnv_lane.py does, so that every module of the package can import them by
name. <root> is the folder three levels up from this file: spdk_prototype/ in the repository,
<stage>/dnv in a stage (both keep the repository's layout below them).

Nothing is imported here beyond the standard library: the pure modules (names, sizes, bitmap's
mapping functions) stay importable on a build host, where their unit tests run
(lab/tests/unit). Everything that starts or talks to SPDK runs only on the lane, behind the
harness's marker guard (common.ensure_root, spdk_proc.SpdkProc.start).

Modules:
    names    main's id, name and NQN formats, the lab's SPDK names, NVMe identities; parsers
    sizes    the size arithmetic: mirror data offset, side size, md_size, growth limit
    rpc      RecordingClient (every call logged; a read-only mode), typed calls, errno helpers
    model    the control-plane record (the etcd stand-in) and the syncups built from it
    node     a node's local store: atomic per-object files, revision, term and fence gates, rows
    bitmap   used clusters (F3) and allocated clusters (F4) paging; clusters -> mirror regions
             through the concat layout; token 0 and the data-bitmap responders
    world    the lane topology: processes, cores, memory, ports, addresses, start-up, cleanup
    status   status readers and the "pool sound" and "nothing left" predicates
    dn, cn   the DN and CN agents
    host, loads          the kernel and SPDK hosts, the journaled loads
    flows    the worker's procedures and the base flows (flows.M4_FLOWS: DN role, pool and
             volume life cycle, host IO, growth, data bitmap, discard, no space, status, the
             converge); flows_m5 the failover flows; flows_m6 the leg operation flows; flows_m7
             the snapshot flows; flows_m8 the flow of one full slice of four; flows_m10 the
             transfer and clone flows; flows_m11 single_path (a Linux host on one path) and the
             cases recorded at one slice only
    snapshots   the CN agent's step 11b (torn deletes, the GC of hidden snapshots, takes under a
             gate barrier) and its pure rules
    owners   the cluster owners of a store's metadata image (bsinspect.py's parsers)
    faults, inspect, hostcheck, failover   faults, reads of what reached the legs, the host
             check, the worker's failover steps (inspect is dnvlab.inspect, never a top-level
             module, so Python's own is not shadowed)
    hazard   the hazard case (decision row 142): the stale read a deposed primary could give
             after a failover, a step per part over an existing pool (the kit's case
             x_stale_read runs it)
    legs, legflows, faults_m6, oracle   the CN agent's leg step (with the lineage hold), the
             worker's leg operations, the leg faults, the raw compare of the legs
    stripes  the CN agent's stripes over several slices and the stripe's maps
    clones   the CN agent's clones (the source and the member views, the esnap clone lvols, the
             hydrator, the final check, the detach)
    campaign the consistency campaign's scenarios and oracle (lab/campaign/run_campaign.py runs
             them as the suite campaign)
"""

import os
import sys

sys.dont_write_bytecode = True

PACKAGE_DIR = os.path.dirname(os.path.abspath(__file__))
LAB_DIR = os.path.dirname(PACKAGE_DIR)
ROOT_DIR = os.path.dirname(LAB_DIR)
PYTHON_DIR = os.path.join(ROOT_DIR, 'python')
HARNESS_DIR = os.path.join(ROOT_DIR, 'mirror', 'test', 'harness')

for _d in (HARNESS_DIR, PYTHON_DIR):
    if _d not in sys.path:
        sys.path.insert(0, _d)
