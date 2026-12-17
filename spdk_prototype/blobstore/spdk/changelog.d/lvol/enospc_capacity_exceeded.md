A write or Write Zeroes to an lvol bdev that fails because the lvol store is full (no free cluster,
or no free metadata page to map a new cluster; the blobstore returns -ENOSPC) now completes with the
NVMe status Capacity Exceeded (generic status code type, status code 0x81) instead of
`SPDK_BDEV_IO_STATUS_FAILED`. The NVMe-oF target passes it to the host, which can tell a full store
from a failing device (Linux reports ENOSPC after its retries). SCSI consumers (iSCSI, vhost-scsi)
see CHECK CONDITION with the sense key MEDIUM ERROR for such a command instead of ABORTED COMMAND.
