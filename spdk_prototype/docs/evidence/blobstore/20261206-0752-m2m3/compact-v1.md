> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

M3, bdevperf QD1 write_zeroes, -t 15 per cell, medians of 2 runs (VM-only, emulated devices, prototype)

| Base | Size | WZ/s | MiB/s zeroed | p50 lat (us) | p99 lat (us) | max (us) |
|---|---|---|---|---|---|---|
| local aio --fallocate (native: fallocate ZERO_RANGE) | 1 MiB | 1,554,962 | 1,554,962 | 0.6 | 0.7 | 1,512 |
| local aio --fallocate (native: fallocate ZERO_RANGE) | 4 MiB | 1,521,749 | 6,086,996 | 0.6 | 1.0 | 551.3 |
| local aio --fallocate (native: fallocate ZERO_RANGE) | 16 MiB | 1,433,836 | 22,941,374 | 0.6 | 1.1 | 554.0 |
| NVMe/TCP to DN, aio --fallocate (native end to end) | 1 MiB | 213,540 | 213,540 | 4.3 | 19.6 | 6,205 |
| NVMe/TCP to DN, aio --fallocate (native end to end) | 4 MiB | 212,840 | 851,361 | 4.3 | 19.4 | 3,888 |
| NVMe/TCP to DN, aio --fallocate (native end to end) | 16 MiB | 211,291 | 3,380,658 | 4.3 | 19.2 | 5,384 |
| local aio, no fallocate (bdev-layer emulation, via passthru) | 1 MiB | 400 | 400 | 1,559 | 2,024 | 2,504,480 |
| local aio, no fallocate (bdev-layer emulation, via passthru) | 4 MiB | 90 | 361 | 5,756 | 7,069 | 4,000,445 |
| local aio, no fallocate (bdev-layer emulation, via passthru) | 16 MiB | 30 | 485 | 22,587 | 27,927 | 3,171,221 |
| NVMe/TCP to DN, aio no fallocate (WZ on the wire, DN emulates) | 1 MiB | 385 | 385 | 1,242 | 1,428 | 4,683,994 |
| NVMe/TCP to DN, aio no fallocate (WZ on the wire, DN emulates) | 4 MiB | 125 | 501 | 4,301 | 5,275 | 5,087,401 |
| NVMe/TCP to DN, aio no fallocate (WZ on the wire, DN emulates) | 16 MiB | 28 | 444 | 16,896 | 293,100 | 4,022,856 |

M2 (1), 4 KiB writes at QD1 from the kernel NVMe/TCP host, 512 per run, medians of 3 runs (VM-only, emulated devices, prototype)

| Cluster | DN base | zero-on-allocate | first write p50 / p99 / mean (us) | overwrite p50 / p99 (us) | first write IOPS | p50 cost of zeroing (on - off, us) |
|---|---|---|---|---|---|---|
| 1 MiB | aio --fallocate (native WZ) | off | 536.6 / 675.8 / 546.3 | 272.4 / 407.6 | 1,822 | - |
| 1 MiB | aio --fallocate (native WZ) | on | 553.0 / 675.8 / 558.9 | 272.4 / 370.7 | 1,783 | 16.4 |
| 1 MiB | aio, no fallocate (DN emulates WZ) | off | 528.4 / 634.9 / 536.0 | 276.5 / 387.1 | 1,855 | - |
| 1 MiB | aio, no fallocate (DN emulates WZ) | on | 1,860 / 2,343 / 1,896 | 272.4 / 337.9 | 526 | 1,331 |
| 4 MiB | aio --fallocate (native WZ) | off | 528.4 / 643.1 / 539.6 | 284.7 / 362.5 | 1,841 | - |
| 4 MiB | aio --fallocate (native WZ) | on | 544.8 / 667.6 / 560.7 | 272.4 / 358.4 | 1,777 | 16.4 |
| 4 MiB | aio, no fallocate (DN emulates WZ) | off | 544.8 / 675.8 / 562.2 | 276.5 / 411.6 | 1,771 | - |
| 4 MiB | aio, no fallocate (DN emulates WZ) | on | 5,276 / 11,993 / 5,754 | 284.7 / 370.7 | 173 | 4,731 |

M2 (2), fio randwrite 4 KiB on a fresh 2 GiB thin lvol until every cluster is allocated, medians of 3 runs (VM-only, emulated devices, prototype)

| Cluster | DN base | zero-on-allocate | QD1: s to full / MiB/s until full / MiB/s to 50% | QD32: s to full / MiB/s until full / MiB/s to 50% | QD32 fio p50 / p99 (us) |
|---|---|---|---|---|---|
| 1 MiB | aio --fallocate (native WZ) | off | 5.33 / 11.66 / 8.5 | 4.13 / 15.05 / 10.1 | 6,980 / 54,264 |
| 1 MiB | aio --fallocate (native WZ) | on | 5.36 / 11.60 / 8.2 | 4.22 / 14.75 / 9.4 | 6,848 / 72,876 |
| 1 MiB | aio, no fallocate (DN emulates WZ) | off | 5.36 / 11.59 / 8.4 | 4.09 / 15.20 / 10.0 | 6,980 / 56,361 |
| 1 MiB | aio, no fallocate (DN emulates WZ) | on | 10.50 / 5.92 / 1.8 | 8.06 / 7.72 / 2.8 | 6,455 / 101,188 |
| 4 MiB | aio --fallocate (native WZ) | off | 0.98 / 11.14 / 8.1 | 0.74 / 14.91 / 10.3 | 5,603 / 57,934 |
| 4 MiB | aio --fallocate (native WZ) | on | 0.99 / 10.96 / 8.0 | 0.76 / 14.55 / 9.2 | 3,785 / 71,828 |
| 4 MiB | aio, no fallocate (DN emulates WZ) | off | 0.98 / 11.04 / 7.9 | 0.74 / 14.91 / 10.1 | 5,866 / 57,934 |
| 4 MiB | aio, no fallocate (DN emulates WZ) | on | 5.22 / 2.08 / 1.0 | 4.86 / 2.26 / 1.0 | 6,390 / 1,920,991 |
