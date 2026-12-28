# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The kit's four stacks: raw.py (stack 1, the raw disk bdev over NVMe/TCP), stock.py (stack 2,
stock SPDK: a thin lvol on stock raid1; and 2b, the same inside dnv_tgt under the fork's lvol),
dnv.py (stack 3, through the lab's flows, each cost switched), kernel.py (stack 4, a kernel
stack built by hand as a baseline: a pure command generator with an executor, lane-skipped) and
kstack.py (stack 4 as a Stack). common.py holds what they share.

make(rc, case) returns the Stack of a case. Nothing here runs at import."""


def make(rc, case, layout=None, sub=None):
    """The Stack of a matrix case (matrix.Case) in a run context (runner.RunCtx); layout: a
    resolved layout other than the run's (the CN core sweep); sub: a sub-folder of the case's."""
    if case.stack == 'raw':
        from .raw import RawStack
        return RawStack(rc, case, layout, sub)
    if case.stack == 'stock':
        from .stock import StockStack
        return StockStack(rc, case, layout, sub)
    if case.stack == 'dnv':
        from .dnv import DnvStack
        return DnvStack(rc, case, layout, sub)
    if case.stack == 'kernel':
        from .kstack import KernelStack
        return KernelStack(rc, case, layout, sub)
    raise ValueError('stack %r' % (case.stack,))
