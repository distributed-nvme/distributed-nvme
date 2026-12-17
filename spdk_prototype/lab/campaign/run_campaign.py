#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The consistency campaign's lane suite: fault injection under load with a strict oracle, over
the lab (lab/dnvlab/campaign.py holds the scenarios and the oracle).

Each case is one scenario in a World of its own (lab/dnvlab/world.py), as the lab's cases are;
--repeat is the campaign's iteration count. It prints one "DNV-RESULT campaign.<scenario>
PASS|FAIL reps=<K> failed=<n>" line per scenario; scripts/vm-run.sh compares them with
LANE_CASES[campaign]. Run it on the lane only, from a stage (scripts/vm-run.sh campaign).

The scenarios, most important first: see lab/dnvlab/campaign.py.

The options: the lab's (world.add_args, failover.add_args, flows_m10.add_args) and the
campaign's --kill-after S (campaign.add_args: a kill inside an RPC at a fixed time, a
reproducer).
"""

import os
import sys

sys.dont_write_bytecode = True

_LAB_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if _LAB_DIR not in sys.path:
    sys.path.insert(0, _LAB_DIR)

import dnvlab  # noqa: E402,F401  (puts python/ and the mirror harness on sys.path)
import dnv_lane  # noqa: E402
from dnvlab import campaign, failover, flows_m10, world  # noqa: E402

S = dnv_lane.Suite('campaign', __doc__)


def run_scenario(ctx, name):
    """One scenario in a World of its own (its world_needs over the run's options)."""
    fn = getattr(campaign, name)
    with world.World(ctx, needs=getattr(fn, 'world_needs', None)) as w:
        return fn(w)


def _case(name):
    def case(ctx):
        return run_scenario(ctx, name)
    case.__name__ = name
    case.__doc__ = (getattr(campaign, name).__doc__ or '').split('\n')[0]
    return case


for _n in campaign.SCENARIOS:
    S.case(_n)(_case(_n))


def add_args(ap):
    world.add_args(ap)
    failover.add_args(ap)
    flows_m10.add_args(ap)
    campaign.add_args(ap)


if __name__ == '__main__':
    sys.exit(S.main(extra_args=add_args))
