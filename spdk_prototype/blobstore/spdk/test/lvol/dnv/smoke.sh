#!/usr/bin/env bash
#  SPDX-License-Identifier: BSD-3-Clause
#  All rights reserved.
#
# F0: harness check. Not an SPDK defect test: it must pass on every build.
# DN1 (aio 1 GiB) -> CN store lvs0 (4 MiB clusters) -> thin lvol lv0 (512 MiB) -> kernel host.
# Write a pattern, kill -9 the CN, restart, load the store by examine, read the pattern back.

testdir=$(readlink -f "$(dirname "$0")")
rootdir=$(readlink -f "$testdir/../../..")
source "$rootdir/test/common/autotest_common.sh"
source "$testdir/common.sh"

dnv_init smoke

smoke() {
	local pat lvs_uuid ok=1 detail=""

	dnv_start_dn 1 aio:1G
	dnv_start_cn
	dnv_cn_attach 1
	lvs_uuid=$(cn_rpc bdev_lvol_create_lvstore DN1n1 lvs0 -c 4194304)
	cn_rpc bdev_lvol_create -l lvs0 -t lv0 512
	dnv_export lvs0/lv0
	dnv_host_connect

	pat=$(dnv_mkpat a)
	dnv_write "$pat" 0
	if ! dnv_check "$pat" 0; then
		ok=0 detail+="readback-before-kill-mismatch "
	fi

	dnv_host_disconnect
	dnv_kill_cn
	dnv_start_cn
	dnv_cn_attach 1
	dnv_examine DN1n1
	if ! dnv_lvs_exists lvs0; then
		ok=0 detail+="store-not-loaded-after-restart "
	elif [[ $(dnv_lvs_field lvs0 uuid) != "$lvs_uuid" ]]; then
		ok=0 detail+="uuid-changed "
	fi
	if dnv_cn_log_has "Performing recovery on blobstore"; then
		detail+="recovery-ran(expected) "
	fi
	dnv_export lvs0/lv0
	dnv_host_connect
	if ! dnv_check "$pat" 0; then
		ok=0 detail+="readback-after-restart-mismatch "
	fi
	dnv_unexport

	if ((ok)); then
		dnv_result smoke PASS "${detail:-ok}"
	else
		dnv_result smoke FAIL "$detail"
	fi
}

run_test "dnv_smoke" smoke
dnv_finish
