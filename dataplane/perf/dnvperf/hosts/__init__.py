# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""The kit's hosts: fio through the kernel NVMe/TCP host (fio.py) and spdk_nvme_perf, a
userspace NVMe/TCP host (nvmeperf.py). Each module's parsers are pure; its run() runs only on a
marked test machine (common.require_test_vm)."""
