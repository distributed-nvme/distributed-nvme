#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
#
# Runs unit-test programs and prints a summary table; used by "make unit-run".
#
#   mk/unit-run.sh --logs DIR [--timeout SECONDS] [--title TEXT] NAME=PATH=EXPECT...
#
# EXPECT is the number of CUnit tests the program must run and pass (the recorded result), "ok"
# for a program that prints "all ok" (any case) when it passes, or "any" (exit status and CUnit
# failures only). Each program runs in its own directory; its whole output goes to DIR/NAME.log
# and is shown (the end of it) only when it fails.
#
# A program fails when it exits non-zero or times out, when CUnit reports a failed test or
# assert or prints no summary, when its test count differs from EXPECT, or when the output holds
# a sanitizer report. Exit status: 0 when all pass, 1 otherwise.
set -u

logs=
timeout_s=600
title="unit tests"
specs=()

while [ $# -gt 0 ]; do
	case "$1" in
	--logs) logs=$2; shift 2 ;;
	--timeout) timeout_s=$2; shift 2 ;;
	--title) title=$2; shift 2 ;;
	-*) echo "unit-run: unknown option $1" >&2; exit 2 ;;
	*) specs+=("$1"); shift ;;
	esac
done
[ -n "$logs" ] || { echo "unit-run: --logs DIR is required" >&2; exit 2; }
[ ${#specs[@]} -gt 0 ] || { echo "unit-run: no program given" >&2; exit 2; }
mkdir -p "$logs"

SAN_RE='ERROR: AddressSanitizer|ERROR: LeakSanitizer|SUMMARY: AddressSanitizer|SUMMARY: UndefinedBehaviorSanitizer|runtime error:'

rows=()
failed=()
for spec in "${specs[@]}"; do
	name=${spec%%=*}
	rest=${spec#*=}
	bin=${rest%=*}
	expect=${rest##*=}
	log=$logs/$name.log
	echo "=== $name"
	if [ ! -x "$bin" ]; then
		echo "    not built: $bin"
		rows+=("$name|MISSING|-|-|-|-|-|-|$expect")
		failed+=("$name")
		continue
	fi
	start=$(date +%s)
	(cd "$(dirname "$bin")" && exec timeout "$timeout_s" "./$(basename "$bin")") > "$log" 2>&1
	rc=$?
	secs=$(($(date +%s) - start))
	san=$(grep -cE "$SAN_RE" "$log")
	why=()
	[ "$rc" = 0 ] || why+=("exit status $rc$([ "$rc" = 124 ] && echo ' (timeout)')")
	[ "$san" = 0 ] || why+=("$san sanitizer report line(s)")
	tests=- passed=- tfail=- asserts=-
	if grep -q '^Run Summary' "$log"; then
		# CUnit: "tests  Total Ran Passed Failed Inactive", "asserts Total Ran Passed Failed n/a"
		read -r _ ttotal tests passed tfail _ < <(grep -E '^ +tests ' "$log" | tail -1)
		read -r _ asserts _ _ afail _ < <(grep -E '^ +asserts ' "$log" | tail -1)
		[ "${tfail:-x}" = 0 ] || why+=("$tfail failed test(s)")
		[ "${afail:-x}" = 0 ] || why+=("$afail failed assert(s)")
		[ "$tests" = "$ttotal" ] || why+=("ran $tests of $ttotal tests")
		case "$expect" in
		any) ;;
		ok) why+=("prints a CUnit summary, but \"all ok\" is expected") ;;
		*) [ "$tests" = "$expect" ] || why+=("ran $tests tests, the recorded number is $expect") ;;
		esac
	else
		case "$expect" in
		any) ;;
		ok) grep -qix 'all ok' "$log" || why+=("no \"all ok\" line") ;;
		*) why+=("no CUnit summary") ;;
		esac
	fi
	if [ ${#why[@]} -eq 0 ]; then
		result=PASS
		echo "    PASS"
	else
		result=FAIL
		failed+=("$name")
		echo "    FAIL: $(IFS=';'; echo "${why[*]}")"
		echo "    --- end of $log:"
		tail -40 "$log" | sed 's/^/    | /'
	fi
	rows+=("$name|$result|$tests|$passed|$tfail|$asserts|$san|$secs|$expect")
done

echo
echo "$title"
printf '  %-16s %-7s %6s %7s %7s %9s %10s %8s  %s\n' program result tests passed failed asserts sanitizer seconds expected
for r in "${rows[@]}"; do
	IFS='|' read -r n res t p f a s sec e <<< "$r"
	case "$e" in
	ok) e='"all ok"' ;;
	any) e='-' ;;
	*) e="$e tests" ;;
	esac
	printf '  %-16s %-7s %6s %7s %7s %9s %10s %8s  %s\n' "$n" "$res" "$t" "$p" "$f" "$a" "$s" "$sec" "$e"
done
if [ ${#failed[@]} -gt 0 ]; then
	echo "unit tests FAILED: ${failed[*]} (logs: $logs)"
	exit 1
fi
echo "all ${#rows[@]} unit-test programs passed (logs: $logs)"
exit 0
