# Carried 2026-12-06 with the old test summaries (labels: docs/HISTORY.md): paths rewritten mechanically, nothing else changed.
import sys
f, t, anchor = sys.argv[1], sys.argv[2], sys.argv[3]
s = open(f).read(); tests = open(t).read()
assert "struct ut_config {" in s
s = s.replace("struct ut_config {", tests + "struct ut_config {", 1)
anchor = anchor.replace("\\t", "\t") + "\n"
assert anchor in s, anchor
names = [l.split("(")[0].split()[-1] for l in tests.splitlines() if l.startswith("rvx_") and l.endswith("(void)")]
reg = anchor + "".join("\t\tCU_ADD_TEST(suite_bs, %s);\n" % n for n in names if "esnap" not in n) \
             + "".join("\t\tCU_ADD_TEST(suite_esnap_bs, %s);\n" % n for n in names if "esnap" in n)
s = s.replace(anchor, reg, 1)
open(f, "w").write(s)
print(names)
