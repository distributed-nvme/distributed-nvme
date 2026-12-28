# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of perf/aws/facts.sh, the facts collector that runs on an AWS instance: it parses
(bash -n; shellcheck where the build host has it), its embedded Python compiles, it writes
nothing outside its temporary folder except in the trim test, and the trim test refuses the root
disk, a mounted drive and any model but the instance store's before it writes. Read from the
source, but for two runs: the script with a wrong argument, which stops before anything is
read, and its trim_test function with every read it makes stubbed and python3 (the step that
writes) a stub that records whether it started."""

import os
import re
import shutil
import subprocess
import tempfile
import unittest

SOURCE = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', 'aws', 'facts.sh')


def source():
    with open(SOURCE) as f:
        return f.read()


def function(text, name):
    """The body of a bash function NAME() { ... } (up to the first '}' alone on a line)."""
    m = re.search(r'^%s\(\) \{.*?^\}$' % re.escape(name), text, re.S | re.M)
    assert m, name
    return m.group(0)


def heredocs(text):
    """[(start offset, body)] of every <<'PY' heredoc."""
    return [(m.start(), m.group(1)) for m in
            re.finditer(r"<< 'PY'\n(.*?)^PY$", text, re.S | re.M)]


def without_heredocs_and_comments(text):
    text = re.sub(r"<< 'PY'\n.*?^PY$", "<< 'PY'", text, flags=re.S | re.M)
    return '\n'.join(ln for ln in text.splitlines() if not ln.lstrip().startswith('#'))


class Syntax(unittest.TestCase):

    def test_bash_n(self):
        r = subprocess.run(['bash', '-n', SOURCE], capture_output=True, text=True)
        self.assertEqual(r.returncode, 0, r.stderr)

    def test_shellcheck(self):
        sc = shutil.which('shellcheck')
        if not sc:
            self.skipTest('no shellcheck on this host')
        r = subprocess.run([sc, '-S', 'warning', SOURCE], capture_output=True, text=True)
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)

    def test_python_compiles(self):
        docs = heredocs(source())
        self.assertEqual(len(docs), 2)          # the summary and the trim test
        for at, body in docs:
            compile(body, '%s:heredoc@%d' % (SOURCE, at), 'exec')

    def test_header(self):
        text = source()
        self.assertTrue(text.startswith('#!/usr/bin/env bash\n'))
        self.assertIn('SPDX-License-Identifier: MIT', text.splitlines()[1])
        self.assertIn('Copyright (c) 2026 dnv authors', text.splitlines()[2])

    def test_a_wrong_label_writes_nothing(self):
        for args in (['Bad Label'], [], ['a', 'b'], ['ok', '--format']):
            r = subprocess.run(['bash', SOURCE] + args, capture_output=True,
                               stdin=subprocess.DEVNULL)
            self.assertEqual(r.returncode, 2, args)
            self.assertEqual(r.stdout, b'', args)


class ReadOnly(unittest.TestCase):

    def test_main_reads_its_script_no_further(self):
        """bash -s reads the script from stdin: main runs with stdin from /dev/null, so no
        command eats the rest of the script; only the tar reaches stdout (fd 3)."""
        text = source()
        self.assertIn('\nexec 3>&1 1>&2\nmain "$@" < /dev/null\n', text)
        self.assertEqual(len(re.findall(r'>&3', without_heredocs_and_comments(text))), 1)
        self.assertIn('tar -C "$tmp" -czf - "facts-$label" >&3', text)
        self.assertNotIn('set -e', text)                # a failed read never stops it

    def test_writes_only_below_its_folder(self):
        """Outside trim_test every redirection goes to $out (the temporary folder), /dev/null or
        the other standard streams, and no command that changes a device, a module, a package
        or a service appears."""
        text = source()
        trim = function(text, 'trim_test')
        rest = without_heredocs_and_comments(text.replace(trim, ''))
        targets = re.findall(r'(?<![<>&\d])\d?>>?\s*("[^"]*"|[^\s;)|]+)', rest)
        self.assertTrue(targets)
        for t in targets:
            self.assertTrue(t.startswith('"$out/') or t in ('/dev/null', '&1', '&2', '&3'), t)
        for bad in (r'\brm\b(?! -rf "\$tmp")', r'\bmv\b', r'\bcp\b',
                    r'(?<![\w-])dd\s+(?!--version)', r'\btee\b',
                    r'\bmkfs', r'\bwipefs\b', r'\bblkdiscard\b', r'\bmodprobe\b', r'\binsmod\b',
                    r'\brmmod\b', r'\bapt(-get)?\b', r'(?<![\w-])dpkg\s',
                    r'\bsystemctl\s+(start|stop|restart|enable|disable|mask)',
                    r'\bsysctl\s+-w', r'\bnvme\s+(format|write|dsm|sanitize|reset|ns-)',
                    r'setup\.sh', r'169\.254\.169\.254', r'\benv\b', r'\bprintenv\b',
                    r'user-data', r'/root/', r'\.ssh'):
            self.assertIsNone(re.search(bad, rest), bad)
        summary = [b for at, b in heredocs(text) if 'O_RDWR' not in b]
        self.assertEqual(len(summary), 1)
        for bad in ('O_RDWR', 'O_WRONLY', 'pwrite', 'BLKDISCARD', "'w'", "'a'", 'unlink',
                    'remove', 'subprocess'):
            self.assertNotIn(bad, summary[0])
        self.assertIn('mktemp -d', text)
        self.assertIn('rm -rf "$tmp"', text)

    def test_the_trim_test_runs_only_when_asked(self):
        text = source()
        calls = [m.start() for m in re.finditer(r'^\s*\(\(trim\)\) && trim_test$', text, re.M)]
        self.assertEqual(len(calls), 1)
        self.assertEqual(len(re.findall(r'\btrim_test\b', text)), 3)    # header note, def, call


class Summary(unittest.TestCase):
    """The summary's Python run on a folder of captures: AWS's torn write prevention fields are
    read at bytes 640 to 647 of the raw Identify Namespace data (AWS's "bytes 256 to 263" count
    from the vendor-specific data, which starts at byte 384) and decoded; absolute bytes 256 to
    263 are not the fields."""

    def summary(self, raw, ds=9):
        body = [b for at, b in heredocs(source()) if 'O_RDWR' not in b]
        self.assertEqual(len(body), 1)
        with tempfile.TemporaryDirectory() as out:
            files = {'kernel-release.txt': 'k\n', 'lockdown.txt': '[none]\n',
                     'id-ctrl-nvme1.json': '{"mn": "Amazon EC2 NVMe Instance Storage  ", '
                                           '"oacs": 8, "oncs": 4, "vwc": 0, "mdts": 5, '
                                           '"awupf": 0}',
                     'id-ns-nvme1n1.json': '{"nlbaf": 0, "flbas": 0, "nawupf": 0, "dlfeat": 0, '
                                           '"lbafs": [{"ms": 0, "ds": %d, "rp": 0}]}' % ds}
            for name, text in files.items():
                with open(os.path.join(out, name), 'w') as f:
                    f.write(text)
            if raw is not None:
                with open(os.path.join(out, 'id-ns-nvme1n1.bin'), 'wb') as f:
                    f.write(raw)
            r = subprocess.run(['python3', '-', out], input=body[0], capture_output=True,
                               text=True, timeout=60)
            self.assertEqual(r.returncode, 0, r.stderr)
            lines = [ln for ln in r.stdout.splitlines() if ln.startswith('nvme1n1 ')]
            self.assertEqual(len(lines), 1, r.stdout)
            return lines[0]

    @staticmethod
    def raw(at640, decoy=b'\x01' * 8):
        b = bytearray(4096)
        b[256:264] = decoy                      # absolute 256 to 263: not AWS's fields
        b[640:648] = at640
        return bytes(b)

    def test_the_fields_at_640_decoded(self):
        """The i4i.2xlarge's capture: 256 blocks (128 KiB) at most, a 4 KiB granularity, a
        1 GiB boundary, for 512-byte blocks."""
        line = self.summary(self.raw(bytes.fromhex('ff000700ffff1f00')))
        self.assertIn('twp=[ff 00 07 00 ff ff 1f 00] ntwpu=255 (256 blocks, 131072 B) '
                      'ntwpg=7 (8 blocks, 4096 B) ntwpb=2097151 (2097152 blocks, 1073741824 B)',
                      line)
        self.assertIn('formats=[0:ds=9(512 B),ms=0 in use]', line)
        self.assertNotIn('01 01', line)

    def test_no_boundary_other_block_size_and_short_data(self):
        line = self.summary(self.raw(bytes.fromhex('0000000000000000'), decoy=b'\xff' * 8))
        self.assertIn('twp=[00 00 00 00 00 00 00 00] ntwpu=0 (1 blocks, 512 B) ntwpg=0 '
                      '(1 blocks, 512 B) ntwpb=0 (no boundary)', line)
        line = self.summary(self.raw(bytes.fromhex('0100000000000000')), ds=12)
        self.assertIn('ntwpu=1 (2 blocks, 8192 B)', line)
        self.assertIn('twp=short (640 bytes)', self.summary(bytes(640)))
        self.assertIn('twp=-', self.summary(None))

    def test_the_hex_capture_reads_640(self):
        text = source()
        self.assertIn('rec "id-ns-$n.640-647.hex" od -A d -t x1 -j 640 -N 8 "$out/id-ns-$n.bin"',
                      text)
        self.assertNotIn('-j 256', text)


class TrimTest(unittest.TestCase):

    def setUp(self):
        self.trim = function(source(), 'trim_test')

    def test_it_refuses_before_it_writes(self):
        """Every refusal (no instance-store drive, the root disk unresolved or the candidate,
        another model, mounted, swap, partitions, holders) is decided and returned from before
        the Python that opens the drive for writing."""
        t = self.trim
        write = t.index('os.O_RDWR')
        ret = t.index('return 0')
        self.assertLess(ret, t.index('python3 -'))
        for why in ('no namespace of the model', 'could not be resolved',
                    'holds the root file system', 'is not an instance-store drive',
                    'is mounted', 'is used as swap', 'has partitions', 'has holders'):
            self.assertLess(t.index(why), ret, why)
        self.assertLess(ret, write)
        self.assertIn('[[ $r == "$cand" ]] && why="$cand holds the root file system"', t)
        self.assertIn('[[ $(ns_model "$n") == "$INSTANCE_MODEL" ]] || continue', t)
        self.assertIn("INSTANCE_MODEL='Amazon EC2 NVMe Instance Storage'", source())
        self.assertEqual(t.count('os.open('), 1)

    # trim_test run by bash with facts.sh's definitions (the script up to its last lines), the
    # reads it makes stubbed: the namespaces, their models, the root disks, /proc/mounts and
    # /proc/swaps (through grep), lsblk, and sysfs's partitions and holders (through compgen,
    # into a fixture folder); python3 is a stub on PATH that records that it started
    HARNESS = r'''
. "$FIX/defs.sh"
out=$FIX/out
namespaces() { printf '%s\n' $FIX_NAMESPACES; }
ns_model() {
	local n c
	n=$(cat "$FIX/calls.$1" 2> /dev/null || echo 0)
	echo $((n + 1)) > "$FIX/calls.$1"
	c=$FIX/models
	[[ $n -ge 1 && -e $FIX/models.later ]] && c=$FIX/models.later
	sed -n "s/^$1 //p" "$c"
}
root_disks() { [[ -z $FIX_ROOTS ]] || printf '%s\n' $FIX_ROOTS; }
grep() {
	local a=() x
	for x in "$@"; do
		case $x in
		/proc/mounts) a+=("$FIX/mounts") ;;
		/proc/swaps) a+=("$FIX/swaps") ;;
		*) a+=("$x") ;;
		esac
	done
	command grep "${a[@]}"
}
lsblk() { cat "$FIX/lsblk"; }
compgen() { if [[ $1 == -G ]]; then builtin compgen -G "$FIX$2"; else builtin compgen "$@"; fi; }
trim_test
'''
    EBS = 'Amazon Elastic Block Store'
    INST = 'Amazon EC2 NVMe Instance Storage'

    def run_trim(self, roots='nvme0n1', models=None, later=None, mounts='', swaps='', lsblk='',
                 dirs=()):
        """(python3's arguments if it started, else None; trim-test.txt) of trim_test on a
        machine of nvme0n1 (the root's EBS drive) and nvme1n1 (the instance store)."""
        text = source()
        tail = '\nexec 3>&1 1>&2\nmain "$@" < /dev/null\n'
        self.assertEqual(text.count(tail), 1)
        models = models or {'nvme0n1': self.EBS, 'nvme1n1': self.INST}
        with tempfile.TemporaryDirectory() as fix:
            files = {'defs.sh': text[:text.index(tail)] + '\n',
                     'models': ''.join('%s %s\n' % kv for kv in sorted(models.items())),
                     'mounts': '/dev/nvme0n1p1 / ext4 rw 0 0\n' + mounts,
                     'swaps': 'Filename Type Size Used Priority\n' + swaps, 'lsblk': lsblk,
                     'bin/python3': '#!/bin/sh\necho "$@" > "%s/python.started"\ncat > /dev/null\n'
                                    % fix}
            if later:
                files['models.later'] = ''.join('%s %s\n' % kv for kv in sorted(later.items()))
            os.makedirs(os.path.join(fix, 'bin'))
            os.makedirs(os.path.join(fix, 'out'))
            for name, body in files.items():
                with open(os.path.join(fix, name), 'w') as f:
                    f.write(body)
            os.chmod(os.path.join(fix, 'bin', 'python3'), 0o755)
            for d in dirs:
                os.makedirs(os.path.join(fix, d.lstrip('/')))
            env = dict(os.environ, FIX=fix, FIX_ROOTS=roots, FIX_NAMESPACES=' '.join(sorted(
                models)), PATH=os.path.join(fix, 'bin') + os.pathsep + os.environ['PATH'])
            r = subprocess.run(['bash', '-c', self.HARNESS], env=env, capture_output=True,
                               text=True, timeout=60, stdin=subprocess.DEVNULL)
            self.assertEqual(r.returncode, 0, r.stderr)
            started = os.path.join(fix, 'python.started')
            py = None
            if os.path.exists(started):
                with open(started) as f:
                    py = f.read().split()
            with open(os.path.join(fix, 'out', 'trim-test.txt')) as f:
                return py, f.read()

    def test_the_refusals_run(self):
        """A check of the refusals' order in the text alone would pass a refusal with broken
        logic (a wrong comparison in the root disk's loop, say): trim_test runs here against
        stubbed reads. Each case of a refusal leaves python3, the one step that opens the drive
        for writing, unstarted, with the reason recorded; the control case starts it on the
        instance-store drive (a mount of another namespace whose name begins like it refuses
        nothing)."""
        py, txt = self.run_trim(mounts='/dev/nvme1n10 /x ext4 rw 0 0\n')
        self.assertEqual(py, ['-', '/dev/nvme1n1'], txt)
        self.assertTrue(txt.startswith('trim test on /dev/nvme1n1'), txt)
        P = '/sys/block/nvme1n1/'
        for kw, why in (
                ({'roots': 'nvme1n1'}, 'nvme1n1 holds the root file system'),
                ({'roots': 'nvme0n1 nvme1n1'}, 'nvme1n1 holds the root file system'),
                ({'roots': ''}, 'the root file system\'s disk could not be resolved'),
                ({'models': {'nvme0n1': self.EBS, 'nvme1n1': self.EBS}},
                 "no namespace of the model 'Amazon EC2 NVMe Instance Storage'"),
                ({'later': {'nvme0n1': self.EBS, 'nvme1n1': self.EBS}},
                 'nvme1n1 is not an instance-store drive'),
                ({'mounts': '/dev/nvme1n1 /mnt ext4 rw 0 0\n'}, 'nvme1n1 (or a partition of it) '
                 'is mounted'),
                ({'mounts': '/dev/nvme1n1p2 /data xfs rw 0 0\n'}, 'is mounted'),
                ({'lsblk': '/mnt\n'}, 'is mounted'),
                ({'swaps': '/dev/nvme1n1 partition 1000 0 -2\n'}, 'nvme1n1 is used as swap'),
                ({'dirs': [P + 'nvme1n1p1']}, 'nvme1n1 has partitions'),
                ({'dirs': [P + 'holders/dm-0']}, 'nvme1n1 has holders')):
            py, txt = self.run_trim(**kw)
            self.assertIsNone(py, (kw, txt))
            self.assertTrue(txt.startswith('trim test: refused: '), (kw, txt))
            self.assertIn(why, txt.splitlines()[0], kw)
            self.assertIn('nothing written', txt)
        self.assertIn('(root disk: unresolved)', self.run_trim(roots='')[1])

    def test_the_root_disk_is_resolved_by_device_number(self):
        rd = function(source(), 'root_disks')
        self.assertIn('/proc/self/mountinfo', rd)
        self.assertIn('/sys/dev/block/', rd)
        self.assertIn('partition', rd)

    def test_one_mib_at_offset_zero_direct(self):
        t = self.trim
        self.assertIn('SIZE = 1 << 20', t)
        self.assertIn('os.O_DIRECT', t)
        self.assertIn('mmap.mmap(-1, SIZE)', t)
        self.assertIn("struct.pack('QQ', 0, SIZE)", t)
        for kind in ("'pattern'", "'zeros'", "'ones'", "'other'"):
            self.assertIn(kind, t)
        self.assertNotIn('dd ', t)              # uutils dd fails O_DIRECT


if __name__ == '__main__':
    unittest.main()
