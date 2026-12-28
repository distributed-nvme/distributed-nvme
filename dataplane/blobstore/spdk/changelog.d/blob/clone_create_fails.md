`spdk_bs_create_clone()` whose new blob cannot be created (its metadata write fails) or opened
now fails with the error and releases the snapshot. It ignored both errors: it opened the id that
the failed create had given back, and added the NULL blob it got to the snapshot's clones (an
assertion in a debug build, a NULL dereference in a release build). After a failed create the call
reports no blob id. A stock defect: SPDK v26.09 has it, and so does master as of 2026-12-16.
