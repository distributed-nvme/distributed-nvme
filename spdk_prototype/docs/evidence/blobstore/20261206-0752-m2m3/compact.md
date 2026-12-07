> Carried 2026-12-06 with the old test summaries; only paths were rewritten (mechanically), nothing
> else changed. Labels and retired names (`spdk-dnv*`, `blobstore-prototype/`): `docs/HISTORY.md`,
> "Reading carried documents"; SPDK paths without a prefix mean SPDK's own tree.

### M3 bdevperf QD1 write_zeroes, -t 15 per cell, 3 runs: median [min-max] (VM-only, emulated devices, prototype)

| Base | Size | WZ/s | MiB/s zeroed | p50 lat (us) | p99 lat (us) | max (us) |
|---|---|---|---|---|---|---|
| local aio --fallocate (native: fallocate ZERO_RANGE) | 1 MiB | 1,537,245 [1,517,471-1,569,241] | 1,537,245 [1,517,471-1,569,241] | 0.6 [0.6-0.6] | 0.7 [0.6-0.7] | 580 [575-605] |
| local aio --fallocate (native: fallocate ZERO_RANGE) | 4 MiB | 1,531,049 [1,472,869-1,564,534] | 6,124,198 [5,891,474-6,258,137] | 0.6 [0.6-0.6] | 0.7 [0.7-1.6] | 558 [555-594] |
| local aio --fallocate (native: fallocate ZERO_RANGE) | 16 MiB | 1,462,485 [1,278,439-1,523,767] | 23,399,759 [20,455,020-24,380,275] | 0.6 [0.6-0.6] | 1.0 [0.7-3.6] | 558 [555-572] |
| NVMe/TCP to DN, aio --fallocate (native end to end) | 1 MiB | 213,861 [213,748-214,587] | 213,861 [213,748-214,587] | 4.3 [4.3-4.3] | 19.1 [19.1-19.1] | 8,010 [3,524-8,361] |
| NVMe/TCP to DN, aio --fallocate (native end to end) | 4 MiB | 214,157 [213,524-215,249] | 856,628 [854,097-860,997] | 4.3 [4.3-4.3] | 19.2 [18.9-19.9] | 2,955 [689-8,623] |
| NVMe/TCP to DN, aio --fallocate (native end to end) | 16 MiB | 211,808 [210,853-213,718] | 3,388,921 [3,373,655-3,419,492] | 4.3 [4.3-4.3] | 19.3 [19.1-19.5] | 3,349 [1,762-7,573] |
| local aio, no fallocate (bdev-layer emulation, via passthru) | 1 MiB | 397 [327-401] | 397 [327-401] | 1,543 [1,215-1,576] | 1,784-1,970 | 4.17-8.74 s (†) |
| local aio, no fallocate (bdev-layer emulation, via passthru) | 4 MiB | 106 [96-114] | 422 [385-456] | 5,690 [4,727-5,734] | 6,566-6,872 | 4.35-6.32 s (†) |
| local aio, no fallocate (bdev-layer emulation, via passthru) | 16 MiB | 32 [31-33] | 514 [493-533] | 22,149 [16,721-22,236] | 24,863-25,738 | 4.37-5.69 s (†) |
| NVMe/TCP to DN, aio no fallocate (WZ crosses without data, DN emulates) | 1 MiB | 500 [390-527] | 500 [390-527] | 1,215 [1,215-1,220] | 1,390-1,412 | 3.90-5.78 s (†) |
| NVMe/TCP to DN, aio no fallocate (WZ crosses without data, DN emulates) | 4 MiB | 137 [133-145] | 548 [532-580] | 4,268 [4,246-4,312] | 4,706-4,990 | 5.67-6.32 s (†) |
| NVMe/TCP to DN, aio no fallocate (WZ crosses without data, DN emulates) | 16 MiB | 33 [30-37] | 532 [477-593] | 16,721 [16,634-16,809] | 19,260-20,748 | 2.70-6.59 s (†) |

Emulated rows show p99 and max as min-max over the runs. (†) max of emulated cells: multi-second stalls of the virtual disk inside the cell (each cell writes several GB), a range over the runs, not a typical value; the full table has p99.9 too.

### M3 supplement: fallocate(ZERO_RANGE) syscall alone, O_DIRECT ext4 file, medians of 3 runs (VM-only, emulated devices, prototype)

| Size | hole p50 / p99 (us) | unwritten p50 / p99 (us) | written p50 / p99 (us) |
|---|---|---|---|
| 1 MiB | 2.7 / 22.8 | 1.4 / 2.5 | 2.1 / 9.5 |
| 4 MiB | 2.9 / 19.2 | 1.4 / 1.6 | 2.1 / 20.7 |
| 16 MiB | 3.4 / 33.7 | 1.4 / 2.7 | 1.5 / 42.7 |

ctypes call overhead in the same script: ctypes_labs p50 0.30 us (runs: 0.31 / 0.30 / 0.30); ctypes_getppid p50 0.23 us (runs: 0.23 / 0.23 / 0.23)

### M2 (1) 4 KiB first writes at QD1, exact percentiles from per-IO logs, 3 rounds: median [min-max] (VM-only, emulated devices, prototype)

| Cluster | DN base | zero-on-allocate | N per run | first write p50 / p99 / mean (us) | overwrite p50 / p99 (us) | first-write IOPS | stalled first writes per run (> 10 ms and > 10x p50) |
|---|---|---|---|---|---|---|---|
| 1 MiB | aio --fallocate, sparse file (native WZ) | off | 2048 | 543.8 [527.9-554.1] / 618.1 [586.3-675.6] / 549.7 [531.8-560.7] | 278.5 [272.7-286.6] / 331.5 [320.3-372.0] | 1,812 [1,777-1,873] | 0 / 0 / 0 |
| 1 MiB | aio --fallocate, sparse file (native WZ) | on | 2048 | 555.5 [550.8-561.6] / 632.8 [624.2-645.9] / 558.1 [553.8-564.7] | 281.3 [280.2-285.2] / 327.1 [325.8-352.3] | 1,785 [1,765-1,799] | 0 / 0 / 0 |
| 1 MiB | aio, no fallocate, sparse file (DN emulates WZ) | off | 512 | 540.3 [529.0-553.6] / 620.3 [589.1-663.0] / 543.8 [532.7-559.1] | 281.8 [279.1-287.4] / 366.0 [337.6-380.1] | 1,828 [1,777-1,868] | 0 / 0 / 0 |
| 1 MiB | aio, no fallocate, sparse file (DN emulates WZ) | on | 512 | 1,862 [1,790-1,885] / 2,227 [2,127-2,392] / 1,888 [1,806-1,895] | 282.3 [282.2-295.1] / 335.9 [325.8-426.5] | 528 [526-552] | 0 / 0 / 0 |
| 1 MiB | aio --fallocate, file preallocated (control) | off | 2048 | 537.5 [526.0-545.6] / 594.5 [589.9-645.1] / 539.5 [529.1-551.1] | 272.8 [271.8-285.6] / 327.4 [311.3-348.7] | 1,846 [1,807-1,884] | 0 / 0 / 0 |
| 1 MiB | aio --fallocate, file preallocated (control) | on | 2048 | 552.5 [552.4-564.6] / 632.6 [631.5-661.4] / 556.1 [555.3-569.9] | 278.3 [276.7-281.2] / 330.5 [319.0-341.0] | 1,791 [1,747-1,794] | 0 / 0 / 0 |
| 4 MiB | aio --fallocate, sparse file (native WZ) | off | 2048 | 546.1 [535.3-546.8] / 609.3 [599.0-641.8] / 549.7 [538.8-551.2] | 278.0 [277.4-282.4] / 343.4 [324.2-359.6] | 1,812 [1,807-1,850] | 0 / 0 / 0 |
| 4 MiB | aio --fallocate, sparse file (native WZ) | on | 2048 | 548.6 [546.8-556.0] / 654.5 [649.3-760.7] / 556.4 [552.9-562.2] | 277.0 [266.1-283.5] / 316.7 [314.0-330.7] | 1,790 [1,773-1,802] | 0 / 0 / 0 |
| 4 MiB | aio, no fallocate, sparse file (DN emulates WZ) | off | 512 | 541.8 [539.2-545.2] / 662.0 [604.5-796.5] / 548.5 [542.2-552.3] | 278.7 [277.7-285.5] / 347.2 [336.0-374.1] | 1,815 [1,802-1,835] | 0 / 0 / 0 |
| 4 MiB | aio, no fallocate, sparse file (DN emulates WZ) | on | 512 | 5,189 [5,112-5,245] / 6,145 [5,968-6,234] / 5,230 [5,165-5,301] | 291.0 [264.5-293.4] / 376.4 [355.7-395.3] | 191 [188-193] | 0 / 0 / 0 |
| 4 MiB | aio --fallocate, file preallocated (control) | off | 2048 | 537.6 [533.6-538.8] / 612.0 [594.3-683.8] / 540.7 [539.4-544.2] | 279.9 [279.5-281.9] / 324.4 [319.8-333.2] | 1,843 [1,831-1,846] | 0 / 0 / 0 |
| 4 MiB | aio --fallocate, file preallocated (control) | on | 2048 | 546.7 [519.9-550.5] / 641.0 [592.4-659.8] / 551.3 [526.5-555.1] | 279.7 [278.9-292.6] / 351.7 [337.8-358.5] | 1,807 [1,794-1,892] | 0 / 0 / 0 |

### M2 cost of zero-on-allocate: on - off per round, paired by round (VM-only, emulated devices, prototype)

| Cluster | DN base | QD | on - off, p50 per round (us) | median | on - off, mean per round (us) | median | on - off, p99 per round (us) |
|---|---|---|---|---|---|---|---|
| 1 MiB | aio --fallocate, sparse file (native WZ) | 1 | 1.4 / 17.9 / 22.9 | 17.9 | -2.6 / 15.0 / 21.9 | 15.0 | -51.4 / 27.8 / 46.4 |
| 1 MiB | aio --fallocate, sparse file (native WZ) | 32 | 374.3 / 866.7 / 1,134 | 866.7 | 228.7 / 933.6 / 1,006 | 933.6 | 1,024 / 1,477 / 1,523 |
| 1 MiB | aio --fallocate, file preallocated (control) | 1 | 6.9 / 26.3 / 27.0 | 26.3 | 4.2 / 27.0 / 30.4 | 27.0 | -12.5 / 37.0 / 71.4 |
| 1 MiB | aio --fallocate, file preallocated (control) | 32 | 1,027 / 1,132 / 600.7 | 1,027 | 852.2 / 1,149 / 531.8 | 852.2 | 1,585 / 3,948 / 90.7 |
| 1 MiB | aio, no fallocate, sparse file (DN emulates WZ) | 1 | 1,356 / 1,309 / 1,249 | 1,309 | 1,362 / 1,329 / 1,262 | 1,329 | 1,638 / 1,464 / 1,772 |
| 1 MiB | aio, no fallocate, sparse file (DN emulates WZ) | 32 | 39,956 / 41,336 / 41,038 | 41,038 | 39,934 / 41,270 / 41,217 | 41,217 | 73,709 / 73,762 / 70,067 |
| 4 MiB | aio --fallocate, sparse file (native WZ) | 1 | -0.0 / 9.9 / 13.3 | 9.9 | 1.7 / 12.5 / 17.6 | 12.5 | 7.5 / 45.2 / 161.7 |
| 4 MiB | aio --fallocate, sparse file (native WZ) | 32 | 65.9 / 810.6 / 727.1 | 727.1 | -106.5 / 788.0 / 652.1 | 652.1 | -273.1 / 1,147 / -27.2 |
| 4 MiB | aio --fallocate, file preallocated (control) | 1 | -13.7 / 11.7 / 9.1 | 9.1 | -12.9 / 10.9 / 10.6 | 10.6 | -19.6 / -24.0 / 46.7 |
| 4 MiB | aio --fallocate, file preallocated (control) | 32 | 1,492 / 1,339 / 870.7 | 1,339 | 1,178 / 1,147 / 682.0 | 1,147 | 1,806 / -387.5 / 2,780 |
| 4 MiB | aio, no fallocate, sparse file (DN emulates WZ) | 1 | 4,567 / 4,706 / 4,648 | 4,648 | 4,612 / 4,759 / 4,681 | 4,681 | 5,171 / 5,540 / 5,572 |
| 4 MiB | aio, no fallocate, sparse file (DN emulates WZ) | 32 | 153,233 / 149,083 / 150,056 | 150,056 | 151,808 / 149,546 / 150,440 | 150,440 | 261,925 / 258,741 / 264,388 |

### M2 allocation cost without zeroing: first write - overwrite, QD1 (VM-only, emulated devices, prototype)

| Cluster | DN file | off: first write p50 - overwrite p50, per round (us) | median | off: first write mean - overwrite mean, per round (us) |
|---|---|---|---|---|
| 1 MiB | aio --fallocate, sparse file (native WZ) | 267.5 / 265.3 / 255.2 | 265.3 | 270.9 / 269.2 / 251.8 |
| 1 MiB | aio, no fallocate, sparse file (DN emulates WZ) | 241.6 / 271.8 / 261.1 | 261.1 | 244.5 / 268.2 / 261.0 |
| 1 MiB | aio --fallocate, file preallocated (control) | 273.8 / 253.3 / 251.9 | 253.3 | 274.3 / 256.5 / 251.4 |
| 4 MiB | aio --fallocate, sparse file (native WZ) | 269.4 / 263.7 / 257.3 | 263.7 | 273.5 / 265.2 / 257.6 |
| 4 MiB | aio, no fallocate, sparse file (DN emulates WZ) | 267.5 / 253.7 / 263.1 | 263.1 | 270.7 / 252.5 / 266.1 |
| 4 MiB | aio --fallocate, file preallocated (control) | 254.1 / 257.0 / 257.7 | 257.0 | 258.5 / 261.7 / 259.3 |

### M2 (1b) first writes at QD32 (strided, one per cluster) and the QD1 vs QD32 ceiling (VM-only, emulated devices, prototype)

| Cluster | DN base | zero-on-allocate | N per run | QD32 first write: IOPS / p50 / p99 / mean (us) | QD32 overwrite: IOPS / p50 / p99 (us) | QD1 overwrite IOPS | QD1 first-write IOPS |
|---|---|---|---|---|---|---|---|
| 1 MiB | aio --fallocate, sparse file (native WZ) | off | 2048 | 2,146 [2,033-2,155] / 14,763 [14,755-15,568] / 19,346 [18,915-19,965] / 14,762 [14,711-15,585] | 4,675 [4,551-4,718] / 6,804 [6,711-7,014] / 8,461 [8,099-12,668] | 3,543 [3,430-3,549] | 1,812 [1,777-1,873] |
| 1 MiB | aio --fallocate, sparse file (native WZ) | on | 2048 | 2,011 [2,005-2,027] / 15,889 [15,629-15,943] / 20,823 [20,439-20,989] / 15,769 [15,645-15,813] | 4,740 [4,623-4,796] / 6,713 [6,588-6,942] / 7,898 [7,808-7,950] | 3,500 [3,447-3,512] | 1,785 [1,765-1,799] |
| 1 MiB | aio, no fallocate, sparse file (DN emulates WZ) | off | 512 | 2,106 [2,089-2,160] / 14,786 [14,693-15,121] / 26,502 [24,898-26,781] / 15,109 [14,738-15,234] | 4,740 [4,612-4,785] / 6,686 [6,578-6,844] / 7,350 [7,234-7,551] | 3,436 [3,413-3,506] | 1,828 [1,777-1,868] |
| 1 MiB | aio, no fallocate, sparse file (DN emulates WZ) | on | 512 | 570 [565-579] / 55,730 [54,742-56,457] / 100,212 [94,965-100,543] / 55,955 [55,043-56,503] | 4,697 [4,654-4,785] / 6,736 [6,489-6,799] / 7,504 [7,226-8,012] | 3,482 [3,324-3,482] | 528 [526-552] |
| 1 MiB | aio --fallocate, file preallocated (control) | off | 2048 | 2,153 [2,113-2,158] / 14,720 [14,668-14,970] / 19,406 [18,927-19,854] / 14,718 [14,689-15,001] | 4,665 [4,665-4,841] / 6,627 [6,569-6,799] / 12,041 [7,394-13,006] | 3,586 [3,447-3,644] | 1,846 [1,807-1,884] |
| 1 MiB | aio --fallocate, file preallocated (control) | on | 2048 | 2,000 [1,998-2,083] / 15,852 [15,269-15,998] / 20,990 [19,945-22,875] / 15,853 [15,221-15,868] | 4,740 [4,718-4,773] / 6,680 [6,667-6,718] / 8,394 [7,465-12,575] | 3,549 [3,500-3,574] | 1,791 [1,747-1,794] |
| 4 MiB | aio --fallocate, sparse file (native WZ) | off | 2048 | 2,113 [2,094-2,126] / 14,948 [14,808-15,017] / 21,646 [19,879-21,886] / 15,003 [14,918-15,145] | 4,773 [4,729-4,796] / 6,654 [6,638-6,704] / 7,929 [7,249-8,120] | 3,531 [3,488-3,580] | 1,812 [1,807-1,850] |
| 4 MiB | aio --fallocate, sparse file (native WZ) | on | 2048 | 2,035 [2,007-2,106] / 15,535 [15,013-15,828] / 21,373 [21,026-21,859] / 15,570 [15,038-15,791] | 4,982 [4,729-5,081] / 6,363 [6,268-6,760] / 7,551 [7,527-12,064] | 3,561 [3,488-3,696] | 1,790 [1,773-1,802] |
| 4 MiB | aio, no fallocate, sparse file (DN emulates WZ) | off | 512 | 2,160 [2,133-2,169] / 14,711 [14,517-14,845] / 25,370 [25,220-25,895] / 14,770 [14,636-14,945] | 4,785 [4,697-4,923] / 6,577 [6,347-6,723] / 10,002 [7,563-12,675] | 3,506 [3,413-3,506] | 1,815 [1,802-1,835] |
| 4 MiB | aio, no fallocate, sparse file (DN emulates WZ) | on | 512 | 193 [191-194] / 164,573 [163,794-168,078] / 287,146 [284,637-289,758] / 165,076 [164,316-166,753] | 4,530 [4,413-4,785] / 6,847 [6,609-7,101] / 13,347 [7,453-13,617] | 3,390 [3,346-3,657] | 191 [188-193] |
| 4 MiB | aio --fallocate, file preallocated (control) | off | 2048 | 2,160 [2,122-2,202] / 14,655 [14,130-14,730] / 19,279 [18,569-20,840] / 14,679 [14,406-14,942] | 4,740 [4,602-4,853] / 6,595 [6,584-6,650] / 8,120 [7,825-27,815] | 3,531 [3,518-3,537] | 1,843 [1,831-1,846] |
| 4 MiB | aio --fallocate, file preallocated (control) | on | 2048 | 2,029 [2,003-2,033] / 15,622 [15,600-15,994] / 20,452 [20,375-22,060] / 15,624 [15,584-15,826] | 4,623 [4,581-4,773] / 6,784 [6,638-6,828] / 12,995 [7,658-13,086] | 3,506 [3,390-3,537] | 1,807 [1,794-1,892] |

### M2 (2) fio randwrite 4 KiB until every cluster of a fresh 2 GiB lvol is allocated (VM-only, emulated devices, prototype)

| Cluster | DN base | zero-on-allocate | QD1: s to full / MiB/s until full / MiB/s to 50% | QD32: s to full / MiB/s until full / MiB/s to 50% | QD32 fio p50 / p99 over the whole fill (us) |
|---|---|---|---|---|---|
| 1 MiB | aio --fallocate, sparse file (native WZ) | off | 5.44 [5.35-5.69] / 11.42 [10.93-11.61] / 8.1 [7.8-8.1] | 3.99 [3.93-4.03] / 15.56 [15.42-15.86] / 9.9 [9.9-10.3] | 6,980 [6,717-7,045] / 52,167 [51,642-52,691] |
| 1 MiB | aio --fallocate, sparse file (native WZ) | on | 5.50 [5.26-5.60] / 11.31 [11.09-11.81] / 7.8 [7.8-7.9] | 4.03 [4.03-4.14] / 15.47 [15.04-15.50] / 9.5 [9.1-9.7] | 6,783 [6,783-6,848] / 65,798 [65,798-72,876] |
| 1 MiB | aio, no fallocate, sparse file (DN emulates WZ) | off | 5.43 [5.32-5.59] / 11.43 [11.11-11.68] / 8.3 [8.0-8.3] | 3.98 [3.96-4.01] / 15.60 [15.52-15.69] / 9.9 [9.9-10.0] | 6,914 [6,914-6,914] / 52,167 [51,118-53,215] |
| 1 MiB | aio, no fallocate, sparse file (DN emulates WZ) | on | 10.00 [9.80-10.14] / 6.22 [6.13-6.35] / 2.8 [2.7-2.8] | 8.52 [7.63-8.58] / 7.32 [7.25-8.15] / 3.0 [3.0-3.1] | 6,521 [6,521-6,652] / 101,188 [101,188-103,285] |
| 4 MiB | aio --fallocate, sparse file (native WZ) | off | 0.96 [0.96-0.98] / 11.25 [11.11-11.27] / 7.9 [7.9-8.1] | 0.74 [0.74-0.74] / 14.63 [14.61-14.66] / 9.6 [9.6-9.8] | 5,996 [5,996-6,390] / 56,885 [55,837-58,458] |
| 4 MiB | aio --fallocate, sparse file (native WZ) | on | 0.96 [0.94-0.97] / 11.35 [11.20-11.56] / 7.9 [7.8-8.2] | 0.75 [0.75-0.76] / 14.54 [14.49-14.61] / 9.5 [9.4-9.6] | 3,948 [3,523-4,080] / 71,828 [68,682-73,925] |
| 4 MiB | aio, no fallocate, sparse file (DN emulates WZ) | off | 0.95 [0.94-0.98] / 11.39 [11.11-11.55] / 8.0 [7.7-8.1] | 0.74 [0.74-0.74] / 14.73 [14.64-14.82] / 10.1 [9.4-10.1] | 6,193 [5,734-6,455] / 57,410 [56,361-59,507] |
| 4 MiB | aio, no fallocate, sparse file (DN emulates WZ) | on | 3.42 [3.34-3.55] / 3.17 [3.04-3.25] / 0.9 [0.9-0.9] | 3.16 [3.07-3.19] / 3.49 [3.43-3.58] / 1.0 [1.0-1.1] | 6,390 [6,390-6,455] / 187,695 [185,598-193,987] |
