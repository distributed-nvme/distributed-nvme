A load, an offline or live grow, and `spdk_bs_dump()` check the layout the super block names
before they divide by, multiply with or allocate from its fields, and answer -EILSEQ, the answer
for "no valid store", for a layout the blobstore cannot use: a cluster size of 0, not a multiple
of 4 KiB, or below the device's block length; a metadata page below 4 KiB or above the cluster;
an io unit above the cluster; a size of no cluster or of more than `UINT32_MAX` clusters; no
metadata pages; masks that are shorter than what they track, overlap, or run past the next
region; metadata pages past the store's clusters or past 32-bit page numbers. A clean load also
answers -EILSEQ for a mask page whose type is not its own or whose length does not fit the super
block (a used-cluster mask longer than the store is still clipped). The mask buffers are sized in
64 bits. A super block of another bstype still answers -ENXIO, and every layout `spdk_bs_init()`
and the grows write passes. A stock defect: SPDK v26.09 checks only the version, the signature,
the CRC, the bstype and the size, divides by a zero cluster size, sizes a mask buffer with a 32-bit
product and reads the whole mask into it, and checks the masks' headers with asserts that a
release build lacks.
