# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Unit tests of perf/aws/aws_plan.py: it imports no module that could start a process or reach
the network (subprocess, socket, the AWS SDKs, the HTTP and URL modules) and calls nothing that
could (os.system, exec, open, ...), read from its source; and the commands it prints carry the
guard rails (IMDSv2, terminate on shutdown, an ingress rule of one /32 address, the tags, the
dry run first, the deadline at every boot, termination and the nothing-left checks), the timer
check, the three sessions (small, rehearsal, measured) with their refusals, the measured run's
order with a time check before each run, the status wait's tries, the image id, the hand-over by
whole IOMMU groups and the cost lines. Pure, but for two shell checks the printer writes (the
timer check, a time check), run here with bash against a fake ssh in a temporary folder."""

import ast
import calendar
import contextlib
import io
import json
import os
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import time
import unittest

sys.dont_write_bytecode = True
AWS_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..', 'aws')
SOURCE = os.path.join(AWS_DIR, 'aws_plan.py')
sys.path.insert(0, AWS_DIR)

import aws_plan  # noqa: E402

ALLOWED_IMPORTS = {'argparse', 'os', 're', 'shlex', 'sys', 'dnvperf'}
FORBIDDEN_CALLS = {'system', 'popen', 'Popen', 'run', 'call', 'check_call', 'check_output',
                   'spawnl', 'spawnv', 'spawnlp', 'spawnvp', 'execv', 'execvp', 'execve',
                   'execl', 'execlp', 'fork', 'kill', 'urlopen', 'urlretrieve', 'connect',
                   'create_connection', 'getaddrinfo', 'eval', 'exec', 'compile', '__import__',
                   'open', 'remove', 'unlink', 'rmdir', 'mkdir', 'makedirs', 'rename',
                   'replace', 'chmod', 'client', 'resource', 'Session'}


def output(argv):
    buf = io.StringIO()
    with contextlib.redirect_stdout(buf):
        rc = aws_plan.main(argv)
    return rc, buf.getvalue()


def refused(argv):
    """The message of a refusal (rc 2, nothing on stdout)."""
    err = io.StringIO()
    with contextlib.redirect_stderr(err):
        rc, out = output(argv)
    assert rc == 2 and out == '', (argv, rc, out[:200])
    return err.getvalue()


def fixed_clock(bindir):
    """A date in bindir that answers "date -u +%s" with $NOW and passes every other call to the
    real one, and the environment that sets $NOW: the build host's time the clock checks read,
    and the fakes' answers built on it, are then one instant, not two reads a second boundary
    may separate."""
    with open(os.path.join(bindir, 'date'), 'w') as f:
        f.write('#!/bin/sh\nif [ "$#" = 2 ] && [ "$1" = -u ] && [ "$2" = +%%s ]; then echo "$NOW"; '
                'else exec %s "$@"; fi\n' % shlex.quote(shutil.which('date')))
    os.chmod(os.path.join(bindir, 'date'), 0o755)
    return {'NOW': str(int(time.time()))}


SAVED = '/var/tmp/dnvtest/perf/aws-stage-a.resolved.json'
REH_SAVED = '/var/tmp/dnvtest/perf/aws-rehearsal.resolved.json'
DRIVE_SAVED = '/var/tmp/dnvtest/perf/aws-small-drive.resolved.json'
IMAGE = ['--image-id', 'ami-0bea84de378110048']     # the first session's image
# a small session without its image (refused with S1, which launches)
SMALL_NO_IMAGE = ['--mode', 'small', '--price-per-hour', '0.686']
# a later small session: it names the first session's image
SMALL = SMALL_NO_IMAGE + IMAGE
# the box's price and the first session's image: both required for the box
BOX = ['--price-per-hour', '10.982'] + IMAGE
RUN = ['--run', 'abc'] + BOX            # the measured run (the default mode)
# the measured run's runs after the kernel's, in order of value (perf/aws/README.md, section 10)
ORDER = [['raw'], ['stock', 'stock_forklvol'], ['dnv_base'], ['dnv_floor'],
         ['x_failover', 'x_resync', 'x_unclean'],
         ['dnv_zoa_off', 'dnv_legs1', 'dnv_legs3', 'dnv_nogate'],
         ['dnv_slices4', 'dnv_md_inline', 'dnv_cluster4m'], ['x_cores_stock', 'x_cores_dnv']]


def perf_runs(out):
    """[(layout, matrix, [cases] or None, the whole line)] of the printed perf runs, in order."""
    runs = []
    for ln in out.splitlines():
        if ln.startswith('scripts/vm-run.sh') and ' perf -- ' in ln:
            m = re.search(r'--layout (\S+).* --matrix (\S+)(?: --only (\S+))?', ln)
            runs.append((m.group(1), m.group(2), m.group(3).split(',') if m.group(3) else None,
                         ln))
    return runs


def lines(out):
    return out.splitlines()


def stamp(t):
    return time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime(t))


IID = 'i-0123456789abcdef0'
# the watchdog's call, as a fake aws sees its arguments
TERMINATE = ('ec2 terminate-instances --region us-east-1 --instance-ids %s --query '
             'TerminatingInstances[0].[PreviousState.Name,CurrentState.Name] --output text')
SLEEP = shutil.which('sleep') or '/bin/sleep'
UTC = r'\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ'


# S7's fakes, on one virtual clock (the file $CLOCK, in seconds): "date -u +%s" and every date
# without -d read it (@DATE@: the system's date); sleep N moves it N seconds on; each aws call
# moves it $CALL_S on and answers the instance's state at the call's end: running before
# $STOP_AT, shutting-down for 30 s from it, then terminated (with the reason an instance-initiated
# shutdown); an error and nothing on stdout while the clock is in [$DOWN_FROM, $DOWN_TO)
S7_BIN = {
    'date': ('#!/bin/sh\nfor a in "$@"; do case $a in -d|--date*) exec @DATE@ "$@" ;; esac; done\n'
             'exec @DATE@ -d "@$(cat "$CLOCK")" "$@"\n'),
    'sleep': '#!/bin/sh\nn=$(cat "$CLOCK"); echo $(( n + ${1%.*} )) > "$CLOCK"\n',
    'aws': ('#!/bin/sh\nn=$(( $(cat "$CLOCK") + CALL_S )); echo "$n" > "$CLOCK"\n'
            'if [ -n "$DOWN_FROM" ] && [ "$n" -ge "$DOWN_FROM" ] && [ "$n" -lt "$DOWN_TO" ]; then '
            'echo "Could not connect to the endpoint URL" >&2; exit 255; fi\n'
            'if [ "$n" -ge $(( STOP_AT + 30 )) ]; then st=terminated; '
            'elif [ "$n" -ge "$STOP_AT" ]; then st=shutting-down; else st=running; fi\n'
            'case "$*" in *StateReason.Code*) [ $st = running ] && r=None || '
            'r=Client.InstanceInitiatedShutdown; printf \'%s\\t%s\\n\' "$st" "$r" ;; '
            '*) echo "$st" ;; esac\n'),
}


def s7_env(d, env):
    """The environment of S7's lines run in d: S7_BIN's fakes first, the virtual clock d/clock,
    env; none of the run's variables (a shell reads them from resources.env, or has none)."""
    out = {k: v for k, v in os.environ.items()
           if k not in ('DEADLINE', 'IID', 'S7_TIME', 'SELF_UP_AT', 'SELF_STOPPED_AT')}
    out.update(CLOCK=os.path.join(d, 'clock'),
               PATH=os.path.join(d, 'bin') + ':' + os.environ['PATH'], **env)
    return out


def watchdog_bin(d, answers):
    """PATH for the printed watchdog, run in d: an aws that logs its arguments to d/aws.log and
    gives the answers in turn ([exit status, stdout, stderr]; the last one again after the
    list), and a sleep whose 30 s (the watchdog's) take 0.05 s and whose 1 s 0.2 s; then the
    system's."""
    b = os.path.join(d, 'bin')
    os.mkdir(b)
    with open(os.path.join(d, 'answers.json'), 'w') as f:
        json.dump(answers, f)
    log = os.path.join(d, 'aws.log')
    aws = ('#!%s\nimport json, sys\nwith open(%r, "a") as f:\n    f.write(" ".join(sys.argv[1:]) '
           '+ "\\n")\nwith open(%r) as f:\n    n = len(f.readlines())\nwith open(%r) as f:\n'
           '    ans = json.load(f)\nrc, out, err = ans[min(n, len(ans)) - 1]\n'
           'sys.stdout.write(out)\nsys.stderr.write(err)\nsys.exit(rc)\n'
           % (sys.executable, log, log, os.path.join(d, 'answers.json')))
    sleep = ('#!/bin/sh\ncase $1 in 30) exec %s 0.05 ;; 1) exec %s 0.2 ;; esac\nexec %s "$@"\n'
             % (SLEEP, SLEEP, SLEEP))
    for name, body in (('aws', aws), ('sleep', sleep)):
        with open(os.path.join(b, name), 'w') as f:
            f.write(body)
        os.chmod(os.path.join(b, name), 0o755)
    return b + ':/usr/bin:/bin'


def wait_for(path, text, seconds=20):
    """The file's content once it holds text (or what it holds after seconds)."""
    got = ''
    for _ in range(max(1, int(seconds * 20))):
        if os.path.exists(path):
            with open(path) as f:
                got = f.read()
            if text in got:
                break
        time.sleep(0.05)
    return got


def alive(pid):
    """pid is a process, and not a zombie."""
    try:
        os.kill(pid, 0)
        with open('/proc/%d/stat' % pid) as f:
            return f.read().rsplit(')', 1)[1].split()[0] != 'Z'
    except (ProcessLookupError, FileNotFoundError):
        return False


def stop_watchdog(d):
    """Kill a watchdog a test left running in d (its pid file)."""
    p = os.path.join(d, 'results', 'aws', 'abc', 'watchdog.pid')
    if os.path.exists(p):
        with open(p) as f:
            pid = int(f.read().strip() or 0)
        if pid and alive(pid):
            os.kill(pid, 9)


class NothingCalled(unittest.TestCase):

    def tree(self):
        with open(SOURCE) as f:
            return ast.parse(f.read(), SOURCE)

    def test_imports(self):
        names = set()
        for node in ast.walk(self.tree()):
            if isinstance(node, ast.Import):
                names.update(a.name.split('.')[0] for a in node.names)
            elif isinstance(node, ast.ImportFrom):
                names.add((node.module or '').split('.')[0])
        self.assertEqual(names - ALLOWED_IMPORTS, set())
        for bad in ('subprocess', 'socket', 'boto3', 'botocore', 'urllib', 'http', 'requests'):
            self.assertNotIn(bad, names)

    def test_calls(self):
        for node in ast.walk(self.tree()):
            if not isinstance(node, ast.Call):
                continue
            f = node.func
            if isinstance(f, ast.Attribute) and isinstance(f.value, ast.Name) \
                    and f.value.id == 're':
                continue                # re.compile, re.match: patterns
            name = f.id if isinstance(f, ast.Name) else f.attr if isinstance(f, ast.Attribute) \
                else None
            self.assertNotIn(name, FORBIDDEN_CALLS, 'line %d calls %s' % (node.lineno, name))

    def test_what_it_imports_is_pure(self):
        """The modules of the kit it reads imports nothing that could call out either: the
        matrix (and its workloads) wholly; of the layout module, its module-level imports and
        the three functions it calls (load reads the layout file, huge_mb adds its numbers,
        section fills a section's defaults in: the time checks' estimates)."""
        for name, allowed in (('matrix.py', {'collections', '.'}),
                              ('workloads.py', {'collections'})):
            path = os.path.join(AWS_DIR, '..', 'dnvperf', name)
            with open(path) as f:
                tree = ast.parse(f.read(), path)
            names = set()
            for node in ast.walk(tree):
                if isinstance(node, ast.Import):
                    names.update(a.name for a in node.names)
                elif isinstance(node, ast.ImportFrom):
                    names.add(node.module or '.')
            self.assertTrue(names <= allowed, (name, names))
        path = os.path.join(AWS_DIR, '..', 'dnvperf', 'layout.py')
        with open(path) as f:
            tree = ast.parse(f.read(), path)
        top = set()
        for node in tree.body:
            if isinstance(node, ast.Import):
                top.update(a.name for a in node.names)
            elif isinstance(node, ast.ImportFrom):
                top.add(node.module or '.')
        self.assertTrue(top <= {'copy', 'json', 'os', 're'}, top)
        used = [n for n in tree.body if isinstance(n, ast.FunctionDef)
                and n.name in ('load', 'huge_mb', 'section')]
        self.assertEqual(len(used), 3)
        for fn in used:
            for node in ast.walk(fn):
                self.assertNotIsInstance(node, (ast.Import, ast.ImportFrom))
                if isinstance(node, ast.Call):
                    f = node.func
                    name = f.id if isinstance(f, ast.Name) else getattr(f, 'attr', None)
                    self.assertIn(name, ('open', 'load', 'LayoutError', 'isinstance', 'sum', 'int',
                                         'get', 'values', 'dict', 'update'), (fn.name, name))


class Rails(unittest.TestCase):

    def test_the_plan(self):
        rc, out = output(['--run', '20261215a', '--my-ipv4', '203.0.113.7'] + BOX)
        self.assertEqual(rc, 0)
        for needle in ('HttpTokens=required', '--instance-initiated-shutdown-behavior terminate',
                       '--protocol tcp --port 22 --cidr 203.0.113.7/32', 'Key=Project,Value=dnv-perf',
                       'Key=Run,Value=20261215a', 'Key=ExpiresAt,Value=${DEADLINE}',
                       'ResourceType=instance', 'ResourceType=volume',
                       'ResourceType=network-interface', 'ResourceType=security-group',
                       'ResourceType=key-pair', 'Encrypted=true', 'DeleteOnTermination=true',
                       '--dry-run', 'import-key-pair', 'ssh-keygen -t ed25519',
                       'terminate-instances', 'wait instance-terminated', 'describe-volumes',
                       'describe-network-interfaces', 'describe-addresses',
                       'describe-snapshots --owner-ids self', 'describe-images --owners self',
                       'delete-security-group', 'delete-key-pair', 'describe-regions',
                       'dnv-perf-deadline.service', 'shutdown -h', 'to be checked',
                       # the measured run's hard stop: 10 h (perf/aws/README.md, section 10)
                       'AFTER THE OWNER\'S GO C', '+600 minutes',
                       # the box's own hard stop: enabled at every boot, at once when passed or
                       # when the deadline does not parse
                       '[systemctl, enable, --now, dnv-perf-deadline.service]',
                       'WantedBy=multi-user.target',
                       'if [ "\\$t" -le "\\$n" ]; then exec /sbin/shutdown -h now; fi',
                       '[ -n "\\$t" ] || exec /sbin/shutdown -h now',
                       # the zone's default subnet
                       '--subnet-id "$SUBNET"', 'Name=default-for-az,Values=true',
                       # both test-VM variables on the box, its hugepages; in the run's env
                       # file, not an ssh alias
                       'export DNV_TEST_VM_MIRROR=ubuntu@$IP',
                       'scripts/vm-setup.sh --vm blobstore --perf --hugepages 9728',
                       # the key outside the tracked tree
                       '-f results/aws/20261215a/id_ed25519'):
            self.assertIn(needle, out)
        for bad in ('0.0.0.0/0', '::/0', 'iam-instance-profile', 'allocate-address',
                    'spot', 'disable-api-termination'):
            self.assertNotIn(bad, out)
        dry = out.index('--dry-run')
        self.assertLess(dry, out.index('IID=$(aws ec2 run-instances'))

    def test_user_data_is_yaml_with_the_unit(self):
        rc, out = output(RUN)
        body = out.split("user-data.yaml <<EOF\n")[1].split('\nEOF\n')[0]
        body = body.replace('\\$', '$').replace('${DEADLINE}', '2026-12-15T22:00:00Z')
        try:
            import yaml
        except ImportError:
            self.skipTest('no PyYAML here')
        doc = yaml.safe_load(body)
        files = {f['path']: f['content'] for f in doc['write_files']}
        self.assertIn('WantedBy=multi-user.target',
                      files['/etc/systemd/system/dnv-perf-deadline.service'])
        self.assertIn('ExecStart=/usr/local/sbin/dnv-perf-deadline',
                      files['/etc/systemd/system/dnv-perf-deadline.service'])
        self.assertEqual(files['/etc/dnv-perf-deadline'], '2026-12-15T22:00:00Z')
        self.assertIn(['systemctl', 'enable', '--now', 'dnv-perf-deadline.service'],
                      doc['runcmd'])

    def test_phases(self):
        rc, out = output(RUN + ['--matrix', 'aws-reduced'])
        saved = SAVED
        self.assertIn('--layout perf/layouts/aws-stage-a.json --save-resolved %s --matrix smoke '
                      '--only kernel' % saved, out)
        self.assertIn('--layout %s --matrix aws-reduced --only kernel,kernel_slices4' % saved,
                      out)
        # the SPDK phase, its drives on vfio-pci, runs with the saved layout
        spdk = [ln for ln in out.splitlines() if ln.startswith('scripts/vm-run.sh')
                and 'perf --' in ln and 'kernel' not in ln.split('--only')[1]]
        self.assertTrue(spdk)
        for ln in spdk:
            self.assertIn('--layout %s --matrix aws-reduced ' % saved, ln)
        self.assertIn('<build-host-public-ipv4>/32', out)

    def test_the_spdk_phase_runs_one_part_at_a_time(self):
        """vm-run.sh collects a run's results only when it ends, so the SPDK phase is several
        runs, each case in exactly one: a hard stop loses the run in progress, not the phase.
        The runs follow the order of value (perf/aws/README.md, section 10), not the matrix's:
        every case once (sorted equality), in exactly the runs of ORDER, the dnv variants split in
        two."""
        for mx in ('aws-full', 'aws-reduced'):
            rc, out = output(RUN + ['--matrix', mx])
            runs = [ln.split('--only ')[1].split()[0].split(',') for ln in out.splitlines()
                    if ln.startswith('scripts/vm-run.sh') and 'perf --' in ln
                    and '--save-resolved' not in ln]
            kernel, spdk = runs[0], runs[1:]
            self.assertEqual(kernel, ['kernel', 'kernel_slices4'])
            got = [c for r in spdk for c in r]
            want = [c for c in aws_plan.case_names(mx) if c not in kernel]
            self.assertEqual(sorted(got), sorted(want), mx)
            self.assertEqual(len(got), len(set(got)))
            self.assertEqual(spdk, ORDER, mx)
            self.assertEqual(spdk[0], ['raw'])
            self.assertIn(['dnv_base'], spdk)
            self.assertGreaterEqual(len(spdk), 5)
            self.assertIn('a hard stop loses at most the run in progress', out)
        with self.assertRaises(aws_plan.PlanError):
            aws_plan.spdk_runs(['raw', 'a_case_of_no_run'])

    def test_the_drive_of_measure_unclean(self):
        """measure-unclean takes the drive the kit's first run resolved and LBA-checked
        (devices.unclean_traddr of the saved layout), handed over with the DNs' by the kit's
        --hand-over (whole IOMMU groups), not by a list of the DNs' addresses and $UNCLEAN
        written by hand. The layout puts the drive under dnv_blk4k (devices.unclean_blk4k): the
        line passes unclean_load.py's --nvme-blk4k (UNCLEAN_BLK4K_OPTION) and says so."""
        rc, out = output(RUN)
        saved = SAVED
        self.assertIn('UNCLEAN=$(ssh $DNV_SSH_OPTS "$DNV_TEST_VM" "jq -r \'.devices.unclean_traddr '
                      '// empty\' %s")' % saved, out)
        self.assertIn('dnv/perf/run_perf.py --hand-over --layout %s' % saved, out)
        self.assertIn('sudo env PCI_ALLOWED=\'$HAND\' $STAGE/scripts/setup.sh config', out)
        self.assertIn('measure-unclean -- --bases nvme,malloc --nvme-traddr "$UNCLEAN" '
                      '--nvme-blk4k    # S6:',
                      out)
        self.assertIn('its nvme base under dnv_blk4k (--nvme-blk4k)', out)
        self.assertNotIn('has no option for yet', out)
        self.assertNotIn('<a drive no DN uses>', out)

    def test_setup_sh_warnings_foretold(self):
        """With a PCI bridge allowed in a drive's group and one DN drive per group,
        SPDK's setup.sh config prints WARNING lines for a group of several devices (a member
        not on vfio-pci: the bridge, left on its own driver, or a sibling of the list not bound
        yet, since it binds the drives in parallel), which an operator could read as a refused
        hand-over. The config line of every session says which are expected, that the status
        line is the check, and that a WARNING naming any other device is a stop."""
        for argv in (RUN, RUN + ['--mode', 'rehearsal'], ['--run', 'abc'] + SMALL):
            L = lines(output(argv)[1])
            config = [ln for ln in L if 'setup.sh config' in ln and not ln.startswith('#')]
            self.assertEqual(len(config), 1, argv)
            for needle in ('"under the same IOMMU group", "not bound to vfio-pci", "must be '
                           'bound to the same driver") are expected when they name a PCI bridge '
                           'of a listed drive\'s group (left on its own driver by design) or an '
                           'address of the list still on nvme (setup.sh binds the drives in '
                           'parallel)', 'the status line below is the check',
                           'a WARNING that names any other device is a stop: collect, terminate, '
                           'ask'):
                self.assertIn(needle, config[0], argv)
            k = L.index(config[0])
            self.assertIn('setup.sh status', L[k + 1], argv)

    def test_the_watchdogs_credentials(self):
        """The build host's watchdog needs AWS credentials at the deadline: their
        expiry is read first, and the watchdog is checked at every phase boundary."""
        rc, out = output(RUN)
        self.assertIn('aws configure export-credentials --format process', out)
        self.assertIn('must be later than the hard stop', out)
        self.assertIn(aws_plan.WATCHDOG_ALIVE, out)
        self.assertLess(out.index('export-credentials'), out.index('run-instances'))

    def test_the_keys_are_never_printed(self):
        """export-credentials' whole answer holds the keys (long-lived admin keys among them):
        the expiry check's answer goes through a filter that prints the expiry only, so that no
        key reaches the run thread's transcript; run here with bash against a fake aws."""
        rc, out = output(RUN)
        found = [ln for ln in lines(out) if 'export-credentials' in ln]
        self.assertEqual(len(found), 1)
        cmd = found[0].split('    #')[0]
        self.assertIn('export-credentials --format process | python3 -c ', cmd)
        for answer, want in (
                ({'Version': 1, 'AccessKeyId': 'AKIDEXAMPLEKEY', 'SecretAccessKey': 'SECRETVALUE'},
                 'Expiration: none (long-lived keys)'),
                ({'Version': 1, 'AccessKeyId': 'AKIDEXAMPLEKEY', 'SecretAccessKey': 'SECRETVALUE',
                  'SessionToken': 'TOKENVALUE', 'Expiration': '2026-12-15T22:00:00Z'},
                 'Expiration: 2026-12-15T22:00:00Z')):
            with tempfile.TemporaryDirectory() as d:
                b = os.path.join(d, 'bin')
                os.mkdir(b)
                with open(os.path.join(b, 'aws'), 'w') as f:
                    f.write('#!/bin/sh\ncat <<\'EOF\'\n%s\nEOF\n' % json.dumps(answer, indent=2))
                os.chmod(os.path.join(b, 'aws'), 0o755)
                env = dict(os.environ, PATH=b + os.pathsep + os.environ.get('PATH', ''))
                r = subprocess.run(['bash', '-c', cmd], env=env, capture_output=True, text=True,
                                   timeout=30)
            self.assertEqual(r.stdout.strip(), want, r.stderr)
            for secret in ('AKIDEXAMPLEKEY', 'SECRETVALUE', 'TOKENVALUE'):
                self.assertNotIn(secret, r.stdout + r.stderr)

    def test_what_a_refusal_means(self):
        rc, out = output(RUN)
        self.assertIn('# the layout: perf/layouts/aws-stage-a.json.', out)
        self.assertIn('stops that run\'s later cases at once', out)

    def test_the_stop_rule_after_k0_on_the_box(self):
        """The box's first connect is K0's in both box modes (the measured run and the
        rehearsal), and a refusal there is a stop: both print the refusal note before K0 and
        the stop rule right after K0's checks. The rule covers a refusal of fio's CPUs, the
        4096-byte question (decision row 50), a refusal at the resolution of a layout and the
        hand-over's: collect, terminate, ask; never wait on the box; never edit the layout on
        the box. The small instance prints neither (it may wait until its own hard stop:
        perf/aws/README.md, section 11). The kit takes one DN drive per IOMMU group (decision
        row 57), and a PCI bridge in a drive's group is allowed (decision row 58): the rule names
        what is refused (a drive's group with the root drive's controller in it, or any device
        but instance-store drives like it; at the hand-over, a box with fewer groups than the
        layout's DNs), not an IOMMU group as such."""
        for argv in (RUN, RUN + ['--mode', 'rehearsal'],
                     RUN + ['--mode', 'rehearsal', '--runs', 'S1,S5', '--hours', '2.25',
                            '--hard-stop', '2.75']):
            L = lines(output(argv)[1])
            k0 = [i for i, ln in enumerate(L) if ln.startswith('scripts/vm-run.sh') and
                  '# K0:' in ln]
            self.assertEqual(len(k0), 1, argv)
            k0 = k0[0]
            self.assertIn('a refusal of fio\'s CPUs (REFUSED in the case\'s log', L[k0 - 3])
            self.assertTrue(L[k0 - 1].startswith('[ $(( $(date -u +%s)'), L[k0 - 1])
            self.assertTrue(L[k0 + 3].startswith('bash results/aws/abc/timer-check.sh'))
            rule = L[k0 + 4]
            self.assertTrue(rule.startswith('# STOP RULE on the box, from K0 on:'), rule)
            for needle in ('fio\'s CPUs: REFUSED', '4096-byte format', 'D18',
                           'any refusal by K0, by the kit\'s resolution of a layout or by the '
                           'hand-over',
                           'a drive\'s IOMMU group with the root drive\'s controller in it, or '
                           'any device but instance-store drives like it (a PCI bridge is '
                           'allowed)',
                           'a root drive the kit cannot resolve', 'the hand-over refused',
                           'a box with fewer IOMMU groups than the layout\'s DNs',
                           'the kit takes one DN drive per group',
                           'means: collect, terminate, ask', 'Never wait on the box',
                           'never edit the layout on the box'):
                self.assertIn(needle, rule, argv)
            self.assertNotIn('an IOMMU group or the root drive refused', rule)
            self.assertEqual(sum(1 for ln in L if ln.startswith('# STOP RULE')), 1)
        out = output(['--run', 'abc'] + SMALL)[1]
        self.assertNotIn('STOP RULE', out)
        self.assertNotIn('a refusal of fio\'s CPUs', out)

    def test_one_dn_drive_per_iommu_group(self):
        """The kit takes one DN drive per IOMMU group (decision row 57). The rehearsal's facts
        before the setup role say how many groups the layouts' DNs need, and that fewer is a
        refusal at the hand-over; the measured run's note on K0's resolution says how the DNs'
        drives are chosen."""
        L = lines(output(RUN + ['--mode', 'rehearsal'])[1])
        setup = [ln for ln in L if ln.startswith('# 10a. Setup:')]
        self.assertEqual(len(setup), 1)
        self.assertIn('whether IOMMU groups exist, and how many hold the instance-store drives: '
                      'the kit takes one DN drive per group, and with fewer groups than the '
                      'layouts\' 4 DNs the hand-over refuses, the stop rule after K0', setup[0])
        for name in ('aws-stage-a', 'aws-rehearsal'):
            self.assertEqual(aws_plan.pcie_dns(aws_plan.layout_doc(
                'perf/layouts/%s.json' % name)), 4)
        self.assertEqual(aws_plan.pcie_dns(aws_plan.layout_doc(
            'perf/layouts/aws-small-drive.json')), 1)
        self.assertEqual(aws_plan.pcie_dns(aws_plan.layout_doc('perf/layouts/aws-small.json')), 0)
        out = output(RUN)[1]
        self.assertIn('the drives by model, one DN drive per IOMMU group, and the drive of '
                      'measure-unclean\'s nvme base', out)
        # one DN drive per group may put the DNs on both nodes: the note does not say "the DNs
        # and CNs on the drives' node"
        self.assertIn('each DN on its drive\'s NUMA node, the CNs on the node most DNs use;', out)
        self.assertNotIn('the drives\' node', out)

    def test_cost_line(self):
        """At the measured run's 9 h planned and 10 h hard stop (perf/aws/README.md, section 10;
        a 14 h hard stop is refused). Every figure is to the cent, the instance-only ones as the
        totals, so that a small session's header does not read "$3 at the hard stop, instance
        only" beside "$2.82 at the hard stop" for the whole; the price as given."""
        rc, out = output(['--run', 'abc', '--price-per-hour', '10.0', '--hours', '9',
                          '--hard-stop', '10'] + IMAGE)
        self.assertIn('$90.00 planned, $100.00 at the hard stop, instance only', out)
        rc, out = output(['--run', 'abc'] + SMALL)
        self.assertIn('# at 0.686 $/h (to be checked): $2.06 planned, $2.74 at the hard stop, '
                      'instance only; with the 100 GiB root volume, the IPv4 address and the '
                      'query: $2.12 planned, $2.82 at the hard stop', out)

    def test_refusals(self):
        for argv in (['--run', 'A B'], ['--run', 'abc', '--my-ipv4', '203.0.113.0/24'],
                     ['--run', 'abc', '--my-ipv4', '300.1.1.1'],
                     ['--run', 'abc', '--hours', '15', '--hard-stop', '14'],
                     ['--run', 'abc', '--hard-stop', '30'], ['--run', 'abc', '--root-gib', '8'],
                     ['--run', 'abc', '--deadline-utc', 'tomorrow'],
                     ['--run', 'abc', '--deadline-utc', '2026-12-15 22:00']):
            err = io.StringIO()
            with contextlib.redirect_stderr(err):
                rc, out = output(argv + BOX)          # refused for its own reason, not the price
            self.assertEqual(rc, 2, argv)
            self.assertEqual(out, '')
            self.assertIn('aws_plan:', err.getvalue())
            self.assertNotIn('--price-per-hour', err.getvalue())

    def test_the_price_is_required_in_every_mode(self):
        """Every mode refuses to print without --price-per-hour: go B's and go C's caps, and
        go A's price limit, are checked with it."""
        for mode, why in (('small', 'at most $1 an hour'), ('rehearsal', "go B's cap of $40"),
                          ('measured', "go C's cap of $112")):
            msg = refused(['--run', 'abc', '--mode', mode])
            self.assertIn('--price-per-hour: required', msg)
            self.assertIn(why, msg)
        for bad in ('0', '-1'):
            self.assertIn('the on-demand price read today',
                          refused(['--run', 'abc', '--price-per-hour', bad]))

    def test_the_user_data_is_checked_before_the_launch(self):
        """Each call of the run thread is a new shell: user data written in one without
        resources.env holds an empty deadline, which the machine reads as today's midnight
        (date -d ""), so it would stop at once, a box's go spent on a launch that ends early. A
        line before the dry run checks that the file holds this run's deadline in both places,
        that DEADLINE_CAL is the same instant, and that it has not passed; step 4 and that line
        run here with bash, each in a shell of its own."""
        L = lines(output(RUN)[1])
        i = L.index('cat > results/aws/abc/user-data.yaml <<EOF')
        j = L.index('EOF', i)
        check = [k for k, ln in enumerate(L) if 'USER DATA OK' in ln]
        self.assertEqual(len(check), 1)
        self.assertLess(j, check[0])
        self.assertLess(check[0], L.index([ln for ln in L if '--dry-run' in ln][0]))
        write = '\n'.join(L[i:j + 1])
        now = int(time.time())

        def env(t):
            if t is None:
                return {}
            return {'DEADLINE': stamp(t), 'DEADLINE_CAL': time.strftime(
                '%Y-%m-%d %H:%M:%S UTC', time.gmtime(t))}
        later, other = now + 3 * 3600, now + 2 * 3600
        for at_write, at_check, ok in ((later, later, True), (None, later, False),
                                       (None, None, False), (other, later, False),
                                       (now - 60, now - 60, False)):
            with tempfile.TemporaryDirectory() as d:
                os.makedirs(os.path.join(d, 'results', 'aws', 'abc'))
                base = {'PATH': os.environ['PATH'], 'HOME': d}
                for part, e in ((write, env(at_write)), (L[check[0]], env(at_check))):
                    r = subprocess.run(['bash', '-c', part], cwd=d, env=dict(base, **e),
                                       capture_output=True, text=True, timeout=30)
            self.assertEqual(r.stdout.startswith('USER DATA OK'), ok, (at_write, at_check,
                                                                       r.stdout))
            self.assertEqual(r.stdout.startswith('STOP: results/aws/abc/user-data.yaml does not '
                                                 'hold this run\'s deadline'), not ok)
        env_cal = env(later)
        env_cal['DEADLINE_CAL'] = time.strftime('%Y-%m-%d %H:%M:%S UTC', time.gmtime(other))
        with tempfile.TemporaryDirectory() as d:
            os.makedirs(os.path.join(d, 'results', 'aws', 'abc'))
            for part in (write, L[check[0]]):
                r = subprocess.run(['bash', '-c', part], cwd=d, env=dict(
                    PATH=os.environ['PATH'], HOME=d, **env_cal), capture_output=True,
                    text=True, timeout=30)
        self.assertTrue(r.stdout.startswith('STOP:'), r.stdout)    # two instants

    def test_the_money_spent_before(self):
        """A box's hard stop is checked against its go's cap; go A's $10 for every small
        session together and the plan's $200 ceiling need the running totals, which the printer
        cannot know. --spent (this go's earlier sessions) and --spent-total (every session of
        every go), from the progress log, refuse a session whose cost at its last stop (S7: the
        watchdog's 10 minutes included) would pass either; the box's go covers one launch, so
        its --spent is 0; without them a reminder is printed."""
        small = ['--run', 'abc'] + SMALL
        out = output(small)[1]
        self.assertIn('--spent (go A\'s running total in the progress log) not given, so not '
                      'checked', out)
        self.assertIn('--spent-total (the running total in the progress log) not given, so not '
                      'checked: add this session\'s $2.82 to it', out)
        out = output(small + ['--spent', '1.20', '--spent-total', '1.20'])[1]
        self.assertIn('# go A: $1.20 spent before (--spent) and this session\'s $2.82 at its '
                      'last stop: $4.02, within its $10', out)
        self.assertIn('# the plan\'s ceiling: $1.20 spent before (--spent-total) and this '
                      'session\'s $2.82 at its last stop: $4.02, within its $200', out)
        self.assertNotIn('not checked', out)
        self.assertEqual(output(small + ['--spent', '7.1'])[0], 0)         # $9.92
        for argv, why in (
                (small + ['--spent', '7.2'], 'go A\'s total would be $10.02, more than its $10'),
                (small + ['--spent', '7.1', '--self-terminate-test'],      # $2.93 with S7
                 'go A\'s total would be $10.03'),
                (small + ['--steps', 'S1,S3,S7', '--spent', '7.1'], '$10.03'),
                (small + ['--spent-total', '197.5'], 'more than its ceiling of $200'),
                (small + ['--spent', '-1'], '0 or more'),
                (small + ['--spent', '2', '--spent-total', '1'], 'is less than --spent'),
                (RUN + ['--mode', 'rehearsal', '--spent', '1'], 'go B covers one launch'),
                (RUN + ['--spent', '0.5'], 'go C covers one launch'),
                (RUN + ['--spent-total', '90.02'], 'the plan would have spent $200.01')):
            msg = refused(argv)
            self.assertIn(why, msg, argv)
            if '-1' not in argv and 'less' not in why:
                self.assertIn('ask the owner', msg)
        out = output(RUN + ['--spent', '0', '--spent-total', '90'])[1]
        self.assertIn("# go C's cap: $112, which the hard stop's $109.99 stays within", out)
        self.assertIn('$90.00 spent before (--spent-total) and this session\'s $109.99 at its last '
                      'stop: $199.99, within its $200', out)

    def test_the_clocks_at_the_first_login(self):
        """The deadline, the time checks, the watchdog and the cost read the build host's
        clock, which may lag after the laptop slept. A line after the first login (and first in
        a printout without S1) asks the machine for its date -u +%s: more than 60 s apart is a
        STOP that says which way the build host's clock is off. No answer is CLOCK UNREACHABLE,
        a retry, as the timer check's is, not a STOP: an ssh hiccup (sshd restarted by the
        image's first-boot updates) is no skew, and on the box a STOP ends the go. Run with bash
        against an ssh that answers the build host's time plus an offset, nothing (exit 255), or
        no number."""
        for argv in (RUN, ['--run', 'abc'] + SMALL + ['--steps', 'S5']):
            L = lines(output(argv)[1])
            k = [i for i, ln in enumerate(L) if 'CLOCK OK:' in ln]
            self.assertEqual(len(k), 1, argv)
            line = L[k[0]]
            self.assertTrue(line.startswith('m=$(ssh $DNV_SSH_OPTS "$DNV_TEST_VM" "date -u +%s")'),
                            line)
            if argv == RUN:
                login = [i for i, ln in enumerate(L) if 'the first login' in ln and
                         ln.startswith('ok=; for i in')][0]
                self.assertLess(login, k[0])
                self.assertLess(k[0], L.index('bash results/aws/abc/timer-check.sh    # after the '
                                              'first login'))
            else:
                self.assertTrue(L[k[0] - 1].startswith('# S1 is not among the steps'))
            stop = 'STOP: the build host\'s clock and the machine\'s differ by more than 60 s'
            for offset, want in (('0', 'CLOCK OK: 0 s apart'), ('45', 'CLOCK OK'),
                                 ('-45', 'CLOCK OK'),
                                 ('120', stop + ' (the build host\'s is behind by 120 s)'),
                                 ('-120', stop + ' (the build host\'s is ahead by 120 s)'),
                                 ('', 'CLOCK UNREACHABLE: no time from the machine (ssh exit 255)'),
                                 ('x', 'CLOCK UNREACHABLE: no time from the machine (ssh exit 0)')):
                with tempfile.TemporaryDirectory() as d:
                    b = os.path.join(d, 'bin')
                    os.mkdir(b)
                    with open(os.path.join(b, 'ssh'), 'w') as f:
                        f.write('#!/bin/sh\ncase "$CLOCK" in "") exit 255 ;; x) echo soon ;; *) '
                                'echo $(( $(date -u +%s) + CLOCK )) ;; esac\n')
                    os.chmod(os.path.join(b, 'ssh'), 0o755)
                    r = subprocess.run(['bash', '-c', line], capture_output=True, text=True,
                                       timeout=30, env=dict(os.environ, CLOCK=offset, PATH=b + ':'
                                                            + os.environ['PATH'],
                                                            **fixed_clock(b)))
                got = r.stdout.splitlines()[-1]
                self.assertTrue(got.startswith(want), (offset, r.stdout))
                self.assertEqual(got.startswith('STOP'), want.startswith('STOP'))
                if want.startswith('STOP'):
                    self.assertIn('(on the box: collect, terminate, ask)', got)
                if 'UNREACHABLE' in want:
                    self.assertIn('retry this line in a minute, and start nothing before CLOCK OK',
                                  got)

    def test_the_build_hosts_clock_before_the_deadline(self):
        """The check against the machine runs after the launch, but step 2 computes the
        deadline (the machine's own stop, the watchdog, the cost) from the build host's clock
        before it: a skew found at the first login could only end the session, not prevent it.
        So step 1 ends with the build host's clock against AWS's (the Date header of an AWS
        HTTPS answer), before step 2 and anything created. Run with bash against a curl that
        answers a Date offset from the build host's, none, or nothing."""
        for argv in (RUN, RUN + ['--mode', 'rehearsal'], ['--run', 'abc'] + SMALL):
            L = lines(output(argv)[1])
            k = [i for i, ln in enumerate(L) if 'CLOCK OK (AWS)' in ln]
            self.assertEqual(len(k), 1, argv)
            self.assertTrue(L[k[0]].startswith('t_aws=$(curl -4 -s -o /dev/null -D - --max-time 15 '
                                               'https://checkip.amazonaws.com | '), L[k[0]])
            self.assertTrue(L[k[0] + 3].startswith('# 2. The deadline'), L[k[0] + 3])
            self.assertLess(k[0], [i for i, ln in enumerate(L) if ln.startswith('DEADLINE=')][0])
        self.assertNotIn('CLOCK OK (AWS)', output(['--run', 'abc'] + SMALL +
                                                  ['--steps', 'S5'])[1])  # launches nothing
        line = L[k[0]]
        stop = 'STOP: the build host\'s clock and AWS\'s differ by more than 60 s'
        for offset, want in (('0', 'CLOCK OK (AWS): 0 s apart'), ('50', 'CLOCK OK (AWS)'),
                             ('-50', 'CLOCK OK (AWS)'),
                             ('600', stop + ' (the build host\'s is behind by 600 s)'),
                             ('-90', stop + ' (the build host\'s is ahead by 90 s)'),
                             ('none', 'CLOCK UNCHECKED: no time from AWS'),
                             ('', 'CLOCK UNCHECKED: no time from AWS')):
            with tempfile.TemporaryDirectory() as d:
                b = os.path.join(d, 'bin')
                os.mkdir(b)
                with open(os.path.join(b, 'curl'), 'w') as f:
                    f.write('#!/bin/sh\ncase "$CLOCK" in "") exit 28 ;; none) printf \'HTTP/2 200'
                            '\\r\\ncontent-type: text/plain\\r\\n\\r\\n\' ;; *) printf \'HTTP/2 '
                            '200\\r\\ndate: %s\\r\\ncontent-type: text/plain\\r\\n\\r\\n\' '
                            '"$(LC_ALL=C date -u -d @$(( $(date -u +%s) + CLOCK )) '
                            '\'+%a, %d %b %Y %H:%M:%S GMT\')" ;; esac\n')
                os.chmod(os.path.join(b, 'curl'), 0o755)
                r = subprocess.run(['bash', '-c', line], capture_output=True, text=True,
                                   timeout=30, env=dict(os.environ, CLOCK=offset, PATH=b + ':'
                                                        + os.environ['PATH'], **fixed_clock(b)))
            got = r.stdout.splitlines()[-1]
            self.assertTrue(got.startswith(want), (offset, r.stdout, r.stderr))
            if want.startswith('STOP'):
                self.assertIn('set it right', got)
                self.assertIn('create nothing before CLOCK OK', got)

    def test_a_login_loop_that_gives_up_says_so(self):
        """The first login's loop and S6's after the reboot each end in LOGIN OK (the first
        login with its minutes from launch) or STOP, so that a loop that gives up does not end
        as one that logged in; no line of its own prints the minutes. DNV_SSH_OPTS bounds one
        try (ConnectTimeout, the kit's 15 s). Run with bash against an ssh that logs in at a
        given try (or never) and a sleep that takes no time."""
        L = lines(output(['--run', 'abc', '--my-ipv4', '203.0.113.7'] + SMALL)[1])
        self.assertIn('export DNV_SSH_OPTS="-i $D/id_ed25519 -o IdentitiesOnly=yes -o '
                      'UserKnownHostsFile=$D/known_hosts -o StrictHostKeyChecking=accept-new -o '
                      'ConnectTimeout=15"', L)
        first = [ln for ln in L if ln.startswith('ok=; for i in $(seq 1 40); do ')]
        reboot = [ln for ln in L if ln.startswith('sleep 60; ok=; for i in $(seq 1 40); do ')]
        self.assertEqual((len(first), len(reboot)), (1, 1))
        self.assertFalse([ln for ln in L if ln.startswith('echo "minutes from launch')])
        launch = stamp(int(time.time()) - 330)
        for line, ok_text, stop_text in (
                (first[0], 'LOGIN OK (try 3): minutes from launch to the first login: 5',
                 'STOP: no login after 40 tries: terminate (step 12) and stop'),
                (reboot[0], 'LOGIN OK after the reboot (try 3)',
                 'STOP: no login after the reboot in 40 tries')):
            for at, want in (('3', ok_text), ('never', stop_text)):
                with tempfile.TemporaryDirectory() as d:
                    b = os.path.join(d, 'bin')
                    os.mkdir(b)
                    with open(os.path.join(b, 'ssh'), 'w') as f:
                        f.write('#!/bin/sh\necho x >> "%s"\n[ "$(wc -l < "%s")" -eq "$AT" ] '
                                '2> /dev/null\n' % ((os.path.join(d, 'tries'),) * 2))
                    with open(os.path.join(b, 'sleep'), 'w') as f:
                        f.write('#!/bin/sh\nexit 0\n')
                    for n in ('ssh', 'sleep'):
                        os.chmod(os.path.join(b, n), 0o755)
                    r = subprocess.run(['bash', '-c', line], capture_output=True, text=True,
                                       timeout=30, env=dict(os.environ, AT=at, LAUNCH=launch,
                                                            PATH=b + ':' + os.environ['PATH']))
                    with open(os.path.join(d, 'tries')) as f:
                        tries = len(f.readlines())
                self.assertEqual(tries, 3 if at == '3' else 40)
                self.assertTrue(r.stdout.startswith(want), (line[:20], at, r.stdout))

    def test_deadline_given(self):
        rc, out = output(RUN + ['--deadline-utc', '2026-12-15T22:00:00Z'])
        self.assertIn('DEADLINE=2026-12-15T22:00:00Z', out)
        self.assertNotIn('date -u -d', out.split('DEADLINE=2026')[0])


class TimerCheck(unittest.TestCase):
    """The timer check of every session (perf/aws/README.md, section 4): the user data arms two
    stops (the scheduled shutdown and a poweroff timer at the same instant); a script in the
    run's folder asks the machine and echoes TIMER-CHECK PASS or FAIL, printed after the first
    login, after the setup step, after a reboot and after every run."""

    def script(self, out):
        return out.split("timer-check.sh <<'EOF'\n")[1].split('\nEOF\n')[0]

    def test_the_commands(self):
        rc, out = output(RUN)
        body = self.script(out)
        for needle in ('cloud-init status --wait', 'cat /etc/dnv-perf-deadline',
                       'systemctl is-enabled dnv-perf-deadline.service',
                       'systemctl show -p Result -p ExecMainStatus dnv-perf-deadline.service',
                       'cat /run/systemd/shutdown/scheduled',
                       'systemctl is-enabled dnv-perf-poweroff.timer',
                       'systemctl is-active dnv-perf-poweroff.timer',
                       'NextElapseUSecRealtime', 'TIMER-CHECK PASS', 'TIMER-CHECK FAIL',
                       'FAIL: terminate at once', '. "$here/resources.env"', '. "$here/dnv.env"'):
            self.assertIn(needle, body)
        r = subprocess.run(['bash', '-n'], input=body, text=True, capture_output=True)
        self.assertEqual(r.returncode, 0, r.stderr)

    def test_printed_after_login_setup_and_every_run(self):
        rc, out = output(RUN)
        calls = [i for i, ln in enumerate(lines(out))
                 if ln.startswith('bash results/aws/abc/timer-check.sh')]
        runs = [i for i, ln in enumerate(lines(out)) if ln.startswith('scripts/vm-run.sh')
                and (' perf -- ' in ln or 'measure-unclean' in ln)]
        self.assertEqual(len(runs), 11)                     # K0, K1, S1 to S9
        self.assertEqual(len(calls), 2 + len(runs))         # the first login, the setup step
        login = [i for i, ln in enumerate(lines(out)) if 'the first login' in ln and
                 ln.startswith('ok=; for i in')][0]
        setup = [i for i, ln in enumerate(lines(out)) if ln.startswith('scripts/vm-setup.sh')][0]
        self.assertLess(login, calls[0])
        self.assertLess(calls[0], setup)
        self.assertEqual(calls[1], setup + 1)
        for r in runs:
            self.assertTrue([c for c in calls if r < c <= r + 6], lines(out)[r])
        rc, out = output(['--run', 'abc'] + SMALL)
        reboot = [i for i, ln in enumerate(lines(out)) if 'systemctl reboot' in ln][0]
        self.assertTrue(lines(out)[reboot + 2].startswith('bash results/aws/abc/timer-check.sh'))

    def test_user_data_arms_a_poweroff_timer_too(self):
        """A package install that restarts services may lose the scheduled shutdown; a
        systemd timer at the same deadline (a unit file, so it survives a reboot) powers off
        as well, and the timer check verifies both."""
        try:
            import yaml
        except ImportError:
            self.skipTest('no PyYAML here')
        rc, out = output(RUN)
        body = out.split("user-data.yaml <<EOF\n")[1].split('\nEOF\n')[0]
        body = re.sub(r'\\\$', '$', body)
        body = re.sub(r'\$\{DEADLINE_CAL\}', '2026-12-15 22:00:00 UTC', body)
        body = re.sub(r'\$\{DEADLINE\}', '2026-12-15T22:00:00Z', body)
        doc = yaml.safe_load(body)
        files = {f['path']: f['content'] for f in doc['write_files']}
        timer = files['/etc/systemd/system/dnv-perf-poweroff.timer']
        for needle in ('OnCalendar=2026-12-15 22:00:00 UTC', 'Persistent=true',
                       'Unit=dnv-perf-poweroff.service', 'WantedBy=timers.target'):
            self.assertIn(needle, timer)
        self.assertIn('ExecStart=/usr/bin/systemctl poweroff',
                      files['/etc/systemd/system/dnv-perf-poweroff.service'])
        self.assertIn(['systemctl', 'enable', '--now', 'dnv-perf-poweroff.timer'], doc['runcmd'])
        self.assertIn("DEADLINE_CAL=$(date -u -d \"$DEADLINE\" '+%Y-%m-%d %H:%M:%S UTC')", out)

    def run_check(self, answers, ssh_rc=0):
        """The printed timer check, run with bash against a fake ssh that prints answers and
        exits with ssh_rc."""
        rc, out = output(RUN)
        with tempfile.TemporaryDirectory() as d:
            with open(os.path.join(d, 'timer-check.sh'), 'w') as f:
                f.write(self.script(out) + '\n')
            with open(os.path.join(d, 'resources.env'), 'w') as f:
                f.write("DEADLINE='2026-12-15T22:00:00Z'\nIID='i-0abc'\n")
            with open(os.path.join(d, 'dnv.env'), 'w') as f:
                f.write("export DNV_TEST_VM=ubuntu@192.0.2.1\nexport DNV_SSH_OPTS='-o x=y'\n")
            bindir = os.path.join(d, 'bin')
            os.mkdir(bindir)
            with open(os.path.join(bindir, 'ssh'), 'w') as f:
                f.write('#!/bin/sh\ncat "%s"\nexit %d\n' % (os.path.join(d, 'answers'), ssh_rc))
            os.chmod(os.path.join(bindir, 'ssh'), 0o755)
            with open(os.path.join(d, 'answers'), 'w') as f:
                f.write('\n'.join(answers) + '\n')
            env = dict(os.environ, PATH=bindir + os.pathsep + os.environ.get('PATH', ''))
            r = subprocess.run(['bash', os.path.join(d, 'timer-check.sh')], env=env,
                               capture_output=True, text=True, timeout=30)
        return r.returncode, r.stdout

    GOOD = ['cloud_init_rc=0', 'cloud_init=done', 'file=2026-12-15T22:00:00Z',
            'unit_enabled=enabled', 'Result=success', 'ExecMainStatus=0',
            'scheduled_usec=1797372030000000', 'scheduled_mode=poweroff',
            'timer_enabled=enabled', 'timer_active=active', 'timer_next=@1797372000']

    def test_the_pass_rule(self):
        if not shutil.which('bash'):
            self.skipTest('no bash')
        rc, out = self.run_check(self.GOOD)
        self.assertEqual(rc, 0, out)
        self.assertIn('TIMER-CHECK PASS (deadline 2026-12-15T22:00:00Z)', out)
        pretty = [a for a in self.GOOD if not a.startswith('timer_next')] + [
            'timer_next=Tue 2026-12-15 22:00:00 UTC']
        rc, out = self.run_check(pretty)
        self.assertEqual(rc, 0, out)
        for wrong, why in (('cloud_init_rc=1', 'cloud-init'), ('cloud_init=error', 'cloud-init'),
                           ('file=2026-12-15T23:00:00Z', 'deadline-file'),
                           ('unit_enabled=disabled', 'unit-not-enabled'),
                           ('Result=exit-code', 'unit-failed'), ('ExecMainStatus=1', 'unit-failed'),
                           ('scheduled_usec=1797372100000000',
                            'no-poweroff-scheduled-at-the-deadline'),
                           ('scheduled_mode=reboot', 'no-poweroff-scheduled-at-the-deadline'),
                           ('timer_active=inactive', 'poweroff-timer'),
                           ('timer_enabled=disabled', 'poweroff-timer'),
                           ('timer_next=@1797375600', 'poweroff-timer'),
                           ('timer_next=', 'poweroff-timer')):
            key = wrong.split('=')[0]
            rc, out = self.run_check([wrong if a.split('=')[0] == key else a for a in self.GOOD])
            self.assertEqual(rc, 1, (wrong, out))
            self.assertIn('TIMER-CHECK FAIL:', out)
            self.assertIn(why, out.split('TIMER-CHECK FAIL:')[1].splitlines()[0], wrong)
            self.assertIn('FAIL: terminate at once: aws ec2 terminate-instances --instance-ids '
                          'i-0abc', out)
        rc, out = self.run_check([a for a in self.GOOD if not a.startswith('scheduled')])
        self.assertEqual(rc, 1, out)                        # no shutdown scheduled at all

    def test_unreachable_is_no_verdict(self):
        """When ssh itself fails, every field is empty: ssh's exit status 255 gives
        TIMER-CHECK UNREACHABLE (exit 2, retry), not "FAIL: terminate at once", so that a
        passing network blip does not end the box's session and use up its go. A machine that
        answers, but not with the fields, fails."""
        if not shutil.which('bash'):
            self.skipTest('no bash')
        for answers in ([], self.GOOD):
            rc, out = self.run_check(answers, ssh_rc=255)
            self.assertEqual(rc, 2, out)
            self.assertIn('TIMER-CHECK UNREACHABLE: ssh failed (exit 255)', out)
            self.assertNotIn('TIMER-CHECK FAIL', out)
            self.assertNotIn('terminate at once', out)
            self.assertNotIn('TIMER-CHECK PASS', out)
        for ssh_rc in (0, 1):
            rc, out = self.run_check([], ssh_rc=ssh_rc)
            self.assertEqual(rc, 1, out)
            self.assertIn('FAIL: terminate at once', out)
        rc, out = self.run_check(self.GOOD, ssh_rc=1)       # the remote's own status: a verdict
        self.assertEqual(rc, 0, out)


class Small(unittest.TestCase):
    """A small-instance session (go A)."""

    def test_refusals(self):
        for argv, why in ((['--mode', 'small'], 'required'),
                          (['--mode', 'small', '--price-per-hour', '1.2'], 'at most $1'),
                          (SMALL + ['--hard-stop', '6.5'], 'at most 6'),
                          (SMALL + ['--hours', '7', '--hard-stop', '7'], 'at most 6'),
                          (SMALL + ['--instance-type', 'i4i.metal'], 'i4i.2xlarge'),
                          (SMALL + ['--instance-type', 'm5.large'], 'another type needs the owner'),
                          (SMALL + ['--steps', 'S1,S4'], 'setup role (S3)'),
                          (SMALL + ['--steps', 'S1', '--self-terminate-test'], 'setup role (S3)'),
                          (SMALL + ['--steps', 'S8'], 'S1 to S7'),
                          (SMALL + ['--region', 'us-west-2'], 'another region needs the owner')):
            self.assertIn(why, refused(['--run', 'abc'] + argv), argv)
        rc, out = output(['--run', 'abc'] + SMALL + ['--hard-stop', '6', '--hours', '5'])
        self.assertEqual(rc, 0)
        self.assertIn('AFTER THE OWNER\'S GO A', out)
        self.assertIn('--instance-type i4i.2xlarge', out)
        self.assertIn('+360 minutes', out)

    def test_every_step(self):
        rc, out = output(['--run', 'abc', '--my-ipv4', '203.0.113.7'] + SMALL)
        self.assertEqual(rc, 0)
        for sec in ('S1. The guard rails', 'S2. The facts', 'S3. The setup role',
                    'S4. The kernel stack', 'S5. The userspace NVMe path', 'S6. One reboot'):
            self.assertIn(sec, out)
        self.assertNotIn('S7:', out)
        # the setup role for both small layouts' processes (aws-small takes more), with the
        # run's env file
        self.assertIn('scripts/vm-setup.sh --vm blobstore --perf --hugepages %d'
                      % max(aws_plan.layout_facts('perf/layouts/aws-small.json')[1],
                            aws_plan.layout_facts('perf/layouts/aws-small-drive.json')[1]), out)
        for needle in ('export DNV_TEST_VM=ubuntu@$IP', 'export DNV_TEST_VM_MIRROR=ubuntu@$IP',
                       '-o IdentitiesOnly=yes', '-o UserKnownHostsFile=$D/known_hosts',
                       '-o StrictHostKeyChecking=accept-new', '-i $D/id_ed25519',
                       'export DNV_RESULTS_DIR=$D',
                       'minutes from launch to the first login'):
            self.assertIn(needle, out)
        # the facts before (with the trim test) and after the setup role, the kernel packages,
        # the preflight
        before = out.index("'sudo bash -s -- before --trim-test' < perf/aws/facts.sh > "
                           "results/aws/abc/facts-before.tar.gz")
        setup = out.index('scripts/vm-setup.sh')
        after = out.index("'sudo bash -s -- after' < perf/aws/facts.sh")
        pk = out.index('apt-get download $pk')
        pre = out.index('scripts/vm-run.sh --stage build-rel/stage-dnv --class perf preflight')
        self.assertLess(before, setup)
        self.assertLess(setup, after)
        self.assertLess(after, pk)
        self.assertLess(pk, pre)
        self.assertIn('index($2, r)', out)
        self.assertIn('> results/aws/abc/kernel-packages.tar', out)
        # S4, S5
        runs = perf_runs(out)
        self.assertEqual([(r[0], r[1], r[2]) for r in runs], [
            ('perf/layouts/aws-small.json', 'lane', ['kernel', 'kernel_slices4']),
            ('perf/layouts/aws-small.json', 'lane', None),
            (DRIVE_SAVED, 'lane', ['raw', 'dnv_legs1']),
            (DRIVE_SAVED, 'lane', ['dnv_legs1'])])
        self.assertTrue(runs[1][3].split('    #')[0].endswith('--repeat 2'))
        self.assertTrue(runs[2][3].split('    #')[0].endswith('--repeat 2'))
        self.assertTrue(runs[3][3].split('    #')[0].endswith('--only dnv_legs1'))
        resolve = out.index('dnv/perf/run_perf.py --resolve-only --layout '
                            'perf/layouts/aws-small-drive.json --save-resolved %s' % DRIVE_SAVED)
        hand = out.index('dnv/perf/run_perf.py --hand-over --layout %s' % DRIVE_SAVED)
        config = out.index("sudo env PCI_ALLOWED='$HAND' $STAGE/scripts/setup.sh config")
        unclean = out.index('measure-unclean -- --quick --bases nvme,malloc --nvme-traddr '
                            '"$DRIVE" --nvme-blk4k    # S5b')
        reset = out.index("sudo env PCI_ALLOWED='$HAND' $STAGE/scripts/setup.sh reset")
        back = out.index('DRIVE BACK: the kernel lists the instance-store drive again')
        cleared = out.index('STALE STORE CLEARED')
        self.assertTrue(resolve < hand < config < out.index(runs[2][3]) < unclean
                        < out.index(runs[3][3]) < cleared < reset < back)
        self.assertIn('lsblk -d -n -o MODEL | grep -c \'Amazon EC2 NVMe Instance Storage\'', out)
        self.assertIn('nvme list', out)
        # the end: terminated by hand, nothing left
        self.assertIn('\naws ec2 terminate-instances --instance-ids "$IID"', out)
        self.assertIn('go A: $10 for every small-instance session together', out)

    def test_the_stale_store_path_on_the_drive(self):
        """S5a's dnv_legs1 runs never meet a store of an earlier run
        (the first deletes its own at its teardown, raw writes over the drive's start), so its
        note claims no such check; S5c runs dnv_legs1 once more after measure-unclean, whose
        store (UNCLEAN_STORE, unclean_load.py's LVS) is left on the drive, with a time check,
        before the drive goes back; then a line that says whether the kit deleted that store."""
        with open(UNCLEAN_LOAD) as f:
            tree = ast.parse(f.read(), UNCLEAN_LOAD)
        lvs = [n.value.value for n in tree.body if isinstance(n, ast.Assign)
               and [t.id for t in n.targets if isinstance(t, ast.Name)] == ['LVS']]
        self.assertEqual(lvs, [aws_plan.UNCLEAN_STORE])
        rc, out = output(['--run', 'abc'] + SMALL)
        s5a = [r[3] for r in perf_runs(out) if r[2] == ['raw', 'dnv_legs1']][0]
        self.assertNotIn('shows whether a store the first left blocks the next', s5a)
        self.assertIn('no dnv_legs1 meets a store of an earlier run', s5a)
        L = lines(out)
        i = [k for k, ln in enumerate(L) if ln.startswith('# S5c: dnv_legs1 once more')][0]
        self.assertIn('echo "TIME OK: S5c"', L[i + 1])
        self.assertTrue(L[i + 2].startswith('scripts/vm-run.sh --variant release perf -- '
                                            '--layout %s --matrix lane --only dnv_legs1    # S5c'
                                            % DRIVE_SAVED), L[i + 2])
        self.assertIn('(%s)' % aws_plan.UNCLEAN_STORE, L[i + 2])
        check = [ln for ln in L if ln.startswith('R=$(ls -1d "$DNV_RESULTS_DIR"/*-perf')]
        self.assertEqual(len(check), 1)
        # the check run with bash over a collected run: the kit's log line of a deleted store
        # (stacks/common.py, Stack.clear_stale_stores) or of none
        deleted = ('dn1: drive 0000:00:1f.0: deleted lvol store %s (u-1), left on dnv-c-dn1-da '
                   'by an earlier run, before the DN\'s first converge' % aws_plan.UNCLEAN_STORE)
        none = ('dn1: drive 0000:00:1f.0: no store of an earlier run on dnv-c-dn1-da (the load: '
                'Invalid argument)')
        other = deleted.replace(aws_plan.UNCLEAN_STORE, 'dnv-old-dn1')
        for text, want in ((deleted, 'STALE STORE CLEARED'), (none, 'STALE STORE NOT CLEARED'),
                           (other, 'STALE STORE NOT CLEARED')):
            with tempfile.TemporaryDirectory() as d:
                for run, body in (('20261213-1-x-measure-unclean', deleted),
                                  ('20261213-0-x-perf', deleted), ('20261213-2-x-perf', text)):
                    f = os.path.join(d, run, 'vm', 'harness', 't', 'perf', 'dnv_legs1')
                    os.makedirs(f)
                    with open(os.path.join(f, 'test.log'), 'w') as fh:
                        fh.write('x\n%s\ny\n' % body)
                r = subprocess.run(['bash', '-c', check[0]], env=dict(os.environ,
                                                                      DNV_RESULTS_DIR=d),
                                   capture_output=True, text=True, timeout=30)
                got = r.stdout.splitlines()
                self.assertEqual(got[0], text, r.stdout)
                self.assertEqual(got[-1].split(':')[0], want, r.stdout)

    def test_the_steps_chosen(self):
        rc, out = output(['--run', 'abc'] + SMALL + ['--steps', 'S1,S2,S3'])
        self.assertEqual(rc, 0)
        self.assertIn('steps S1,S2,S3', out)
        self.assertIn('S3. The setup role', out)
        self.assertEqual(perf_runs(out), [])
        self.assertNotIn('S4. ', out)
        self.assertNotIn('systemctl reboot', out)
        rc, out = output(['--run', 'abc'] + SMALL + ['--steps', 'S5'])     # a running instance
        self.assertEqual(rc, 0)
        self.assertNotIn('run-instances', out)
        self.assertIn('S1 is not among the steps', out)
        self.assertEqual([r[2] for r in perf_runs(out)], [['raw', 'dnv_legs1'], ['dnv_legs1']])
        self.assertIn('terminate-instances', out)

    def test_self_termination(self):
        """S7: the watchdog 10 minutes after the machine's deadline, nothing terminated by hand,
        then the checks: terminated, an instance-initiated shutdown, the watchdog idle, nothing
        left."""
        rc, out = output(['--run', 'abc'] + SMALL + ['--self-terminate-test'])
        self.assertEqual(rc, 0)
        self.assertIn('steps S1,S2,S3,S4,S5,S6,S7', out)
        self.assertIn('WATCHDOG_AT=$(date -u -d @$(( $(date -u -d "$DEADLINE" +%s) + 600 ))', out)
        self.assertIn('setsid nohup sh results/aws/abc/watchdog.sh "$IID" "$WATCHDOG_AT" '
                      'us-east-1', out)
        self.assertFalse([ln for ln in lines(out) if ln.startswith('aws ec2 terminate-instances')])
        for needle in ('Client.InstanceInitiatedShutdown', 'StateTransitionReason',
                       'SELF-TERMINATION PASS', 'SELF-TERMINATION FAIL', '+ 300 ))',
                       'cat results/aws/abc/watchdog.log; grep -qE ',
                       'Name=tag:Project,Values=dnv-perf', 'describe-volumes',
                       'delete-security-group', 'delete-key-pair', 'watchdog stopped',
                       'key file removed', "the watchdog's 10 minutes included"):
            self.assertIn(needle, out)
        self.assertLess(out.index('SELF-TERMINATION PASS'), out.index('describe-volumes'))
        rc, out = output(['--run', 'abc'] + SMALL + ['--steps', 'S1,S3,S7'])
        self.assertEqual(rc, 0)
        self.assertIn('SELF-TERMINATION PASS', out)
        self.assertIn('--self-terminate-test: a small instance only',
                      refused(RUN + ['--self-terminate-test']))
        self.assertIn('--steps: the small-instance sessions only',
                      refused(RUN + ['--steps', 'S1']))

    def test_whether_the_watchdog_acted(self):
        """S7's "the watchdog acted: the test is void": the watchdog logs the instance's state
        before each attempt, and it acted only if an attempt found the instance still up.
        TerminatingInstances is no sign of it: a terminate call on an instance that already
        terminated itself prints it as well, so a check run after $WATCHDOG_AT (the watchdog
        fires 10 minutes after the deadline) would say PASS and "void" together. The printed
        line, run with bash over watchdog logs."""
        L = lines(output(['--run', 'abc'] + SMALL + ['--self-terminate-test'])[1])
        line = [ln for ln in L if 'the watchdog acted' in ln and not ln.startswith('#')]
        self.assertEqual(len(line), 1)
        self.assertLess(L.index([ln for ln in L if 'SELF-TERMINATION PASS' in ln][0]),
                        L.index(line[0]))
        start = '2026-12-15T21:50:00Z watchdog 4242: terminates %s in us-east-1 at ' \
                '2026-12-15T22:10:00Z' % IID
        done = '2026-12-15T22:10:31Z watchdog 4242: AWS answered %s: done'
        # a log of the CLI's whole answer to a call on an instance that had terminated itself:
        # TerminatingInstances, but no act
        old = json.dumps({'TerminatingInstances': [{
            'CurrentState': {'Code': 48, 'Name': 'terminated'}, 'InstanceId': IID,
            'PreviousState': {'Code': 48, 'Name': 'terminated'}}]}, indent=4).splitlines()
        for log, acted in (
                (None, False), ([start], False), (old, False),
                ([start, '2026-12-15T22:10:31Z terminate attempt 1: rc=0 previous=terminated '
                  'current=terminated', done % 'terminated'], False),
                ([start, '2026-12-15T22:10:31Z terminate attempt 1: rc=0 '
                  'previous=shutting-down current=shutting-down', done % 'shutting-down'], False),
                ([start, '2026-12-15T22:10:31Z terminate attempt 1: rc=255 previous=none '
                  'current=none', 'Could not connect to the endpoint URL',
                  '2026-12-15T22:11:01Z terminate attempt 2: rc=0 previous=running '
                  'current=shutting-down', done % 'shutting-down'], True)):
            with tempfile.TemporaryDirectory() as d:
                kd = os.path.join(d, 'results', 'aws', 'abc')
                os.makedirs(kd)
                if log is not None:
                    with open(os.path.join(kd, 'watchdog.log'), 'w') as f:
                        f.write('\n'.join(log) + '\n')
                r = subprocess.run(['bash', '-c', line[0]], cwd=d, capture_output=True,
                                   text=True, timeout=30)
            got = r.stdout.splitlines()[-1]
            self.assertTrue(got.startswith('the watchdog acted: the test is void') if acted
                            else got.startswith('the watchdog did not act'), (log, r.stdout))

    def s7_lines(self):
        """S7's poll, its gate and its check, as printed."""
        L = lines(output(['--run', 'abc'] + SMALL + ['--self-terminate-test'])[1])
        poll = [ln for ln in L if 's7-poll.log' in ln and 'while :' in ln
                and not ln.startswith('#')]
        self.assertEqual(len(poll), 1)
        self.assertIn('st=$(timeout 5 aws ec2 describe-instances ', poll[0])   # each call cut at 5 s
        k = L.index(poll[0])
        self.assertIn('checking', L[k + 1])
        self.assertIn('SELF-TERMINATION PASS (stopped between', L[k + 2])
        return poll[0], L[k + 1], L[k + 2]

    @staticmethod
    def s7_run(d, script, clock, env):
        """script run with bash in d, as a call of the run thread: a new shell that reads
        resources.env first, on the virtual clock at clock (S7_BIN's)."""
        with open(os.path.join(d, 'clock'), 'w') as f:
            f.write('%d\n' % clock)
        return subprocess.run(['bash', '-c', '. results/aws/abc/resources.env; ' + script],
                              cwd=d, capture_output=True, text=True, timeout=120,
                              env=s7_env(d, env))

    @staticmethod
    def s7_dir(d, deadline):
        """d with S7_BIN's date, sleep and aws in d/bin, and the run's resources.env as the
        launch recorded it (DEADLINE and IID)."""
        b = os.path.join(d, 'bin')
        os.mkdir(b)
        for name, body in S7_BIN.items():
            with open(os.path.join(b, name), 'w') as f:
                f.write(body.replace('@DATE@', shlex.quote(shutil.which('date'))))
            os.chmod(os.path.join(b, name), 0o755)
        kd = os.path.join(d, 'results', 'aws', 'abc')
        os.makedirs(kd)
        with open(os.path.join(kd, 'resources.env'), 'w') as f:
            f.write("DEADLINE='%s'\nIID='%s'\n" % (stamp(deadline), IID))
        return kd

    def test_the_time_of_the_machines_own_stop(self):
        """S7 times the machine's own stop. An instance-initiated shutdown's
        StateTransitionReason may read "User initiated" with no time, so the poll reads AWS's
        state every 10 s (a coarser read moves both edges of the window) from two minutes
        before the deadline until a read that starts 5 minutes after it, each call cut at 5 s;
        the stop lies between the last read that found the instance up and the first that found
        it shutting down or terminated. Early when found so more than 60 s (the clocks'
        allowance) before the deadline; late when found up at or after the window's end (a read
        up at exactly 5 minutes is late, and the loop ends with it, so that no read more can end
        after the gate's wait); ok when the bracket lies wholly inside the window; else unread
        (a bracket across an edge, a stop before the first read, no read in the window, AWS not
        answering), which the check prints as UNTIMED, naming the edge. The line records its
        own result in resources.env and its reads in s7-poll.log, and without DEADLINE and IID
        reads and records nothing. The cases pin the edges themselves. Each line runs here in a
        shell of its own that reads resources.env (the run thread's calls), with bash against a
        date, a sleep and an aws that share one virtual clock (S7_BIN)."""
        poll, gate, check = self.s7_lines()
        dl = 1797372000                       # 2026-12-15T22:00:00Z
        never = dl + 100000
        for why, start, stop, call_s, down, poll_says, s7, says in (
                ('a stop at the deadline', dl - 200, dl + 20, 0, None, 'STOPPED between ', 'ok',
                 'SELF-TERMINATION PASS (stopped between '),
                ('30 s early: the clocks\' allowance', dl - 200, dl - 30, 1, None,
                 'STOPPED between ', 'ok', 'SELF-TERMINATION PASS (stopped between '),
                # the poll waiting from 10 minutes before: the instance up at the first read
                ('100 s early', dl - 600, dl - 100, 0, None, 'STOPPED BEFORE THE DEADLINE',
                 'early', 'SELF-TERMINATION FAIL: the instance stopped itself before its '
                 'deadline'),
                ('100 s early, 3 s a call', dl - 200, dl - 100, 3, None,
                 'STOPPED BEFORE THE DEADLINE', 'early', 'SELF-TERMINATION FAIL: the instance '
                 'stopped itself before its deadline'),
                ('long before the first read', dl - 200, dl - 1500, 0, None,
                 'STOPPED BEFORE THE DEADLINE', 'early', 'SELF-TERMINATION FAIL: the instance '
                 'stopped itself before its deadline'),
                # read up at dl - 68, stopped at dl - 52: the bracket reaches across the clocks'
                # 60 s, so it does not show the stop inside the window
                ('55 s early, 3 s a call', dl - 200, dl - 55, 3, None, 'STOP TIME NOT READ',
                 'unread', 'SELF-TERMINATION UNTIMED'),
                # the edges themselves: read up at dl - 60, down at dl - 50 (ok); read up at
                # dl - 70, down at dl - 60 (across the clocks' edge: unread, not early); read up
                # at dl + 290, down at dl + 300 (ok)
                ('at the clocks\' edge', dl - 200, dl - 55, 0, None, 'STOPPED between ', 'ok',
                 'SELF-TERMINATION PASS (stopped between '),
                ('across the clocks\' edge', dl - 200, dl - 65, 0, None, 'STOP TIME NOT READ',
                 'unread', 'SELF-TERMINATION UNTIMED'),
                ('at the window\'s end', dl - 200, dl + 295, 0, None, 'STOPPED between ', 'ok',
                 'SELF-TERMINATION PASS (stopped between '),
                ('in the window\'s last minute', dl - 200, dl + 250, 3, None, 'STOPPED between ',
                 'ok', 'SELF-TERMINATION PASS (stopped between '),
                ('10 s before the window ends', dl - 200, dl + 290, 0, None, 'STOPPED between ',
                 'ok', 'SELF-TERMINATION PASS (stopped between '),
                # a read up at exactly dl + 300 shows the stop after the window
                ('2 s after the window, read up at its end', dl - 200, dl + 302, 0, None,
                 'NOT STOPPED within 5 minutes', 'late',
                 'SELF-TERMINATION FAIL: not stopped within 5 minutes'),
                ('10 s after the window, 5 s a call', dl - 200, dl + 310, 5, None,
                 'NOT STOPPED within 5 minutes', 'late',
                 'SELF-TERMINATION FAIL: not stopped within 5 minutes'),
                # read up at dl + 298, stopped at dl + 310: across the window's end
                ('5 s after the window, 1 s a call', dl - 200, dl + 305, 1, None,
                 'STOP TIME NOT READ', 'unread', 'SELF-TERMINATION UNTIMED'),
                ('2 s after the window, 3 s a call', dl - 200, dl + 302, 3, None,
                 'STOP TIME NOT READ', 'unread', 'SELF-TERMINATION UNTIMED'),
                ('half a minute after the window', dl - 200, dl + 330, 1, None,
                 'NOT STOPPED within 5 minutes', 'late',
                 'SELF-TERMINATION FAIL: not stopped within 5 minutes'),
                ('never', dl - 200, never, 0, None, 'NOT STOPPED within 5 minutes', 'late',
                 'SELF-TERMINATION FAIL: terminate it now'),
                # a start after an early stop does not pass it
                ('started after the deadline, stopped 20 minutes before it', dl + 30, dl - 1200,
                 0, None, 'STOP TIME NOT READ', 'unread', 'SELF-TERMINATION UNTIMED'),
                # no read in the window: unread, not late
                ('started after the window', dl + 310, dl + 10, 0, None, 'STOP TIME NOT READ',
                 'unread', 'SELF-TERMINATION UNTIMED'),
                ('AWS not answering through the window', dl - 200, dl + 10, 0,
                 (dl - 200, dl + 330), 'STOP TIME NOT READ', 'unread',
                 'SELF-TERMINATION UNTIMED'),
                ('AWS not answering until after an early stop', dl - 200, dl - 110, 0,
                 (dl - 130, dl + 200), 'STOP TIME NOT READ', 'unread',
                 'SELF-TERMINATION UNTIMED'),
                ('up at the first read, then no answer until after an early stop', dl - 200,
                 dl - 100, 0, (dl - 115, dl + 200), 'STOP TIME NOT READ', 'unread',
                 'SELF-TERMINATION UNTIMED'),
                # read up at dl + 265, stopped at dl + 325 (a call that took 25 s)
                ('a slow call across the window\'s end', dl - 200, dl + 305, 25, None,
                 'STOP TIME NOT READ', 'unread', 'SELF-TERMINATION UNTIMED')):
            env = {'STOP_AT': str(stop), 'CALL_S': str(call_s),
                   'DOWN_FROM': str(down[0]) if down else '',
                   'DOWN_TO': str(down[1]) if down else ''}
            with tempfile.TemporaryDirectory() as d:
                kd = self.s7_dir(d, dl)
                r = self.s7_run(d, poll, start, env)
                self.assertTrue([ln for ln in r.stdout.splitlines() if ln.startswith(poll_says)],
                                (why, r.stdout, r.stderr))
                with open(os.path.join(d, 'clock')) as f:
                    end = int(f.read())
                self.assertLessEqual(end, max(start, dl + 300) + 10 + 2 * call_s, why)
                with open(os.path.join(kd, 'resources.env')) as f:
                    res = f.read().splitlines()
                self.assertTrue(res[-1].endswith("S7_TIME='%s'" % s7), (why, res))
                with open(os.path.join(kd, 's7-poll.log')) as f:
                    log = f.read()
                self.assertIn(poll_says, log, why)
                if s7 == 'late':
                    # the read that found it up at the window's end or later is the last
                    reads = [ln for ln in log.splitlines() if re.match(r'\d\d:\d\d:\d\d ', ln)]
                    self.assertTrue(reads[-1].endswith(' running'), (why, log))
                if s7 == 'ok':
                    m = re.search(r"SELF_UP_AT='(%s)' SELF_STOPPED_AT='(%s)'" % (UTC, UTC),
                                  res[-1])
                    up, at = (calendar.timegm(time.strptime(x, '%Y-%m-%dT%H:%M:%SZ'))
                              for x in m.groups())
                    self.assertTrue(up < stop <= at <= up + 10 + 2 * call_s, (why, res[-1]))
                # the check, in a shell of its own, after the window (or now, if later)
                r = self.s7_run(d, gate + '\n' + check, max(end, dl + 400), env)
                out = r.stdout.splitlines()
                self.assertIn('checking', out, (why, r.stdout))
                self.assertTrue([ln for ln in out if ln.startswith(says)], (why, r.stdout))
                if s7 != 'ok':
                    self.assertNotIn('SELF-TERMINATION PASS', r.stdout, why)
                if s7 == 'unread':
                    self.assertIn('the reads bracket it across an edge of the window', r.stdout,
                                  why)
                if s7 == 'ok':
                    # recorded ok: the gate goes on before the window ends
                    r = self.s7_run(d, gate, dl + 100, env)
                    self.assertEqual(r.stdout, 'checking\n', why)
        env = {'STOP_AT': str(dl + 20), 'CALL_S': '0', 'DOWN_FROM': '', 'DOWN_TO': ''}
        with tempfile.TemporaryDirectory() as d:
            kd = self.s7_dir(d, dl)
            # the check without the reading: too early before the deadline + 5 minutes; after
            # it, an instance-initiated shutdown is UNTIMED, not a pass
            for at, says in ((dl + 100, 'too early'), (dl + 305, 'too early'),
                             (dl + 325, 'too early'), (dl + 330, 'SELF-TERMINATION UNTIMED'),
                             (dl + 400, 'SELF-TERMINATION UNTIMED')):
                r = self.s7_run(d, gate + '\n' + check, at, env)
                self.assertTrue(r.stdout.startswith(says) or ('\n' + says) in r.stdout,
                                r.stdout)
                self.assertNotIn('SELF-TERMINATION PASS', r.stdout)
            # the poll in a shell without resources.env reads and records nothing, so that a
            # later shell's gate does not say "checking" half an hour before the deadline
            r = subprocess.run(['bash', '-c', poll], cwd=d, capture_output=True, text=True,
                               timeout=30, env=s7_env(d, env))
            self.assertTrue(r.stdout.startswith('STOP: DEADLINE (\'\') or IID (\'\') is empty'),
                            r.stdout)
            self.assertFalse(os.path.exists(os.path.join(kd, 's7-poll.log')))
            with open(os.path.join(kd, 'resources.env')) as f:
                self.assertNotIn('S7_TIME', f.read())
            r = self.s7_run(d, gate, dl - 1800, env)
            self.assertEqual(r.stdout, 'too early: wait until the line above has recorded its reading (S7_TIME in '
                             'results/aws/abc/resources.env), or 330 s after %s\n' % stamp(dl))
            # an unread time keeps the gate's wait
            with open(os.path.join(kd, 'resources.env'), 'a') as f:
                f.write("SELF_UP_AT='' SELF_STOPPED_AT='' S7_TIME='unread'\n")
            r = self.s7_run(d, gate, dl + 100, env)
            self.assertEqual(r.stdout, 'too early: wait until the line above has recorded its reading (S7_TIME in '
                             'results/aws/abc/resources.env), or 330 s after %s\n' % stamp(dl))
            # a recorded late lets the gate go on before its wait ends
            with open(os.path.join(kd, 'resources.env'), 'a') as f:
                f.write("SELF_UP_AT='%s' SELF_STOPPED_AT='' S7_TIME='late'\n" % stamp(dl + 300))
            r = self.s7_run(d, gate, dl + 312, env)
            self.assertEqual(r.stdout, 'checking\n')
        # a shell with no resources.env at all: the gate stops
        with tempfile.TemporaryDirectory() as d:
            r = subprocess.run(['bash', '-c', gate], cwd=d, capture_output=True, text=True,
                               timeout=30, env=s7_env(d, env))
            self.assertEqual(r.stdout, 'STOP: DEADLINE or IID is empty: . '
                             'results/aws/abc/resources.env first\n')
        # the gate and the check read the poll's record, not their own shell's S7_TIME: a shell
        # that has not read resources.env since the poll recorded (the poll run with &, or in
        # another call) neither waits for the window nor says UNTIMED for a bracketed stop. In
        # a bare shell, after the poll (in a shell of its own) recorded ok: checking at once,
        # and PASS
        with tempfile.TemporaryDirectory() as d:
            self.s7_dir(d, dl)
            self.s7_run(d, poll, dl - 200, env)
            with open(os.path.join(d, 'clock'), 'w') as f:
                f.write('%d\n' % (dl + 100))
            r = subprocess.run(['bash', '-c', gate + '\n' + check], cwd=d, capture_output=True,
                               text=True, timeout=30, env=s7_env(d, env))
            self.assertTrue(r.stdout.startswith('checking\n'), r.stdout)
            self.assertIn('SELF-TERMINATION PASS (stopped between ', r.stdout)

    def test_the_checks_wait_for_termination(self):
        """S7 passes on an instance still shutting-down, which the instance check would list
        and whose network interface would fail the group's delete (DependencyViolation): both
        paths wait for termination, after the self-termination check or the terminate, before
        every nothing-left check."""
        wait = 'aws ec2 wait instance-terminated --instance-ids "$IID"'
        for argv, before in ((['--run', 'abc'] + SMALL + ['--self-terminate-test'],
                              'SELF-TERMINATION PASS'),
                             (['--run', 'abc'] + SMALL, '\naws ec2 terminate-instances'),
                             (RUN, '\naws ec2 terminate-instances')):
            rc, out = output(argv)
            self.assertEqual(out.count('\n' + wait), 1, argv)
            w = out.index('\n' + wait)
            self.assertLess(out.index(before), w)
            for check in ('describe-instances --filters Name=tag:Run', 'describe-volumes',
                          'describe-network-interfaces', 'delete-security-group',
                          'delete-key-pair'):
                self.assertLess(w, out.index(check), (argv, check))

    def test_s7_without_s1_moves_the_watchdog(self):
        """The watchdog of the launch's printout (without S7) acts at the deadline, which would
        race the machine's own stop (the S7 result void, or a false FAIL) and belie the cost
        line's "the watchdog's 10 minutes included": a printout of S7 without S1 moves the
        watchdog to the deadline + 600 s first. The block runs here with bash, its deadline an
        hour past so that the new watchdog acts at once against a fake aws (PATH without the
        real one): the old watchdog (a process whose arguments name the instance) killed, an
        unrelated process of that number left alone, WATCHDOG_AT and the new WATCHDOG recorded,
        terminate-instances called for $IID until AWS answers shutting-down."""
        rc, out = output(['--run', 'abc'] + SMALL + ['--steps', 'S4,S7'])
        self.assertEqual(rc, 0)
        L = lines(out)
        i = [k for k, ln in enumerate(L) if ln.startswith('if %s; then kill "$WATCHDOG"'
                                                          % aws_plan.WATCHDOG_ALIVE)]
        j = [k for k, ln in enumerate(L) if ln.startswith(aws_plan.WATCHDOG_ALIVE + ' && echo '
                                                          '"WATCHDOG alive: pid')]
        self.assertEqual((len(i), len(j)), (2, 1))          # the move, and the end's
        i, j = i[0], j[0]
        self.assertLess(i, j)
        self.assertIn('S7 without S1', L[i - 1])
        self.assertLess(j, out[:out.index('SELF-TERMINATION PASS')].count('\n'))
        self.assertLess(j, L.index([ln for ln in L if ln.startswith('scripts/vm-run.sh')][0]))
        for argv in (SMALL + ['--steps', 'S1,S3,S7'], SMALL + ['--steps', 'S4']):
            self.assertNotIn('S7 without S1', output(['--run', 'abc'] + argv)[1])
        now = int(time.time())
        for old_is_watchdog in (True, False):
            with tempfile.TemporaryDirectory() as d:
                os.makedirs(os.path.join(d, 'results', 'aws', 'abc'))
                path = watchdog_bin(d, [[0, 'running\tshutting-down\n', '']])
                old = subprocess.Popen(['sh', '-c', 'sleep 30; echo %s' % IID]
                                       if old_is_watchdog else ['sleep', '30'])
                try:
                    env = {'PATH': path, 'HOME': d, 'WATCHDOG': str(old.pid),
                           'DEADLINE': stamp(now - 3600), 'IID': IID}
                    r = subprocess.run(['bash', '-c', '\n'.join(L[i:j + 1])], cwd=d, env=env,
                                       capture_output=True, text=True, timeout=60)
                    wlog = wait_for(os.path.join(d, 'results', 'aws', 'abc', 'watchdog.log'),
                                    ': done')
                    with open(os.path.join(d, 'aws.log')) as f:
                        self.assertEqual(f.read(), TERMINATE % IID + '\n')
                    self.assertIn('previous=running current=shutting-down', wlog)
                    with open(os.path.join(d, 'results', 'aws', 'abc', 'resources.env')) as f:
                        res = f.read()
                    self.assertIn('WATCHDOG_AT=%s\n' % stamp(now - 3000), res)
                    self.assertRegex(res, r"WATCHDOG='\d+'\n")
                    self.assertNotIn("WATCHDOG='%d'" % old.pid, res)
                    if old_is_watchdog:
                        self.assertIsNotNone(old.wait(timeout=10), r.stdout)
                        self.assertIn('no old watchdog runs', r.stdout)
                    else:
                        self.assertIsNone(old.poll(), r.stdout)
                finally:
                    old.kill()
                    old.wait()
                    stop_watchdog(d)


class Watchdog(unittest.TestCase):
    """The build host's watchdog, the second hard stop. Step 7 writes watchdog.sh and starts it
    detached (setsid: the run thread's tool shell kills its process group when a call ends),
    only with an instance id and a time, its pid the one it writes itself. At its time it asks
    AWS again until AWS answers shutting-down or terminated (the network may not be back after
    the build host woke up), each attempt logged with its UTC time and the instance's state
    before and after. Every check reads the process's arguments for the instance id, not any
    live process of its number (kill -0). Run here with bash against a fake aws."""

    def block(self, argv=None):
        """The printed step 7: from the script's heredoc to the check after the start."""
        L = lines(output(argv or RUN)[1])
        i = L.index("cat > results/aws/abc/watchdog.sh <<'EOF'")
        j = [k for k, ln in enumerate(L) if ln.startswith(aws_plan.WATCHDOG_ALIVE + ' && echo '
                                                          '"WATCHDOG alive: pid')]
        self.assertEqual(len(j), 1)
        self.assertLess(i, j[0])
        return L, '\n'.join(L[i:j[0] + 1])

    def start(self, d, env, answers, block=None):
        """The block run with bash in d, in a session of its own whose process group is killed
        when the block ends (as the run thread's tool shell does): (stdout, resources.env,
        watchdog.log as it is then)."""
        os.makedirs(os.path.join(d, 'results', 'aws', 'abc'), exist_ok=True)
        e = {'PATH': watchdog_bin(d, answers), 'HOME': d}
        e.update(env)
        p = subprocess.Popen(['bash', '-c', block or self.block()[1]], cwd=d, env=e,
                             stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                             start_new_session=True)
        out = p.communicate(timeout=60)[0]
        try:
            os.killpg(p.pid, 9)
        except ProcessLookupError:
            pass
        kd = os.path.join(d, 'results', 'aws', 'abc')
        with open(os.path.join(kd, 'resources.env')) as f:
            res = f.read()
        return out, res, wait_for(os.path.join(kd, 'watchdog.log'), '', 0)

    def test_refused_without_an_instance_or_a_time(self):
        past = stamp(int(time.time()) - 60)
        for env, why in (({'IID': '', 'WATCHDOG_AT': past}, 'STOP: IID'),
                         ({'IID': IID, 'WATCHDOG_AT': ''}, 'STOP: IID'),
                         ({}, 'STOP: IID'),
                         ({'IID': 'None', 'WATCHDOG_AT': past}, 'WATCHDOG REFUSED'),
                         ({'IID': IID, 'WATCHDOG_AT': 'soon'}, 'WATCHDOG REFUSED')):
            with tempfile.TemporaryDirectory() as d:
                try:
                    out, res, log = self.start(d, env, [[0, 'running\tshutting-down\n', '']])
                    self.assertIn(why, out + log, env)
                    self.assertIn('STOP: no watchdog runs for the instance', out, env)
                    self.assertNotIn('WATCHDOG alive', out)
                    self.assertIn("WATCHDOG=''", res)
                    self.assertFalse(os.path.exists(os.path.join(d, 'aws.log')), env)
                    self.assertFalse(os.path.exists(os.path.join(
                        d, 'results', 'aws', 'abc', 'watchdog.pid')), env)
                finally:
                    stop_watchdog(d)

    def test_it_asks_again_until_aws_confirms(self):
        """At its time: no answer (the network not back), then an answer that is not a stop
        yet, then shutting-down; each attempt a line with its UTC time; AWS's own words of a
        failure kept. A terminated instance ends it at once; an instance AWS no longer knows
        ends it too, said so."""
        past = stamp(int(time.time()) - 60)
        for answers, attempts, last in (
                ([[255, '', 'Could not connect to the endpoint URL\n'],
                  [0, 'running\tstopping\n', ''], [0, 'running\tshutting-down\n', '']], 3,
                 'previous=running current=shutting-down'),
                ([[0, 'terminated\tterminated\n', '']], 1,
                 'previous=terminated current=terminated'),
                ([[254, '', 'An error occurred (InvalidInstanceID.NotFound) when calling the '
                   'TerminateInstances operation\n']], 1, 'AWS does not know %s' % IID)):
            with tempfile.TemporaryDirectory() as d:
                try:
                    out, res, log = self.start(d, {'IID': IID, 'WATCHDOG_AT': past}, answers)
                    log = wait_for(os.path.join(d, 'results', 'aws', 'abc', 'watchdog.log'),
                                   ': done' if 'NotFound' not in answers[-1][2] else 'not know')
                    with open(os.path.join(d, 'aws.log')) as f:
                        self.assertEqual(f.read(), (TERMINATE % IID + '\n') * attempts)
                    tries = re.findall(r'^%s terminate attempt (\d+): rc=(\d+) previous=(\S+) '
                                       r'current=(\S+)$' % UTC, log, re.M)
                    self.assertEqual([t[0] for t in tries],
                                     [str(k + 1) for k in range(attempts)], log)
                    self.assertIn(last, log)
                    self.assertRegex(log, re.compile(r'^%s watchdog \d+: terminates %s in '
                                                     r'us-east-1 at %s$' % (UTC, IID, past),
                                                     re.M))
                    if attempts == 3:
                        self.assertEqual(tries[0][1:], ('255', 'none', 'none'))
                        self.assertIn('Could not connect to the endpoint URL', log)
                        self.assertEqual(tries[1][1:], ('0', 'running', 'stopping'))
                        self.assertIn('AWS answered shutting-down: done', log)
                    with open(os.path.join(d, 'results', 'aws', 'abc', 'watchdog.pid')) as f:
                        self.assertIn("WATCHDOG='%s'" % f.read().strip(), res)
                finally:
                    stop_watchdog(d)

    def test_detached_and_checked_by_its_arguments(self):
        """Started for an hour later: it outlives the process group of the shell that started
        it (setsid), WATCHDOG is its pid, the check after a run finds it by the instance id in
        its arguments and calls an unrelated process of that number gone, and the end's line
        kills it only, then says it stopped."""
        L, block = self.block()
        after = [ln for ln in L if ln.startswith(aws_plan.WATCHDOG_ALIVE + ' && echo '
                                                 '"WATCHDOG alive" ||')]
        end = [ln for ln in L if ln.startswith('if %s; then kill "$WATCHDOG"'
                                               % aws_plan.WATCHDOG_ALIVE)]
        self.assertEqual(len(end), 1)
        self.assertEqual(len(after), 11)                    # K0, K1, S1 to S9
        with tempfile.TemporaryDirectory() as d:
            other = subprocess.Popen(['sleep', '60'])
            try:
                out, res, log = self.start(d, {'IID': IID, 'WATCHDOG_AT': stamp(
                    int(time.time()) + 3600)}, [[0, 'running\tshutting-down\n', '']])
                with open(os.path.join(d, 'results', 'aws', 'abc', 'watchdog.pid')) as f:
                    pid = int(f.read())
                self.assertIn('WATCHDOG alive: pid %d terminates %s' % (pid, IID), out)
                self.assertIn("WATCHDOG='%d'" % pid, res)
                time.sleep(0.3)
                self.assertTrue(alive(pid), 'killed with the shell\'s process group')
                self.assertEqual(os.getsid(pid), pid)       # a session of its own
                self.assertFalse(os.path.exists(os.path.join(d, 'aws.log')))

                def check(line, watchdog, iid=IID):
                    return subprocess.run(['bash', '-c', line], cwd=d, capture_output=True,
                                          text=True, timeout=30, env=dict(
                                              os.environ, WATCHDOG=str(watchdog),
                                              IID=iid)).stdout
                self.assertTrue(check(after[0], pid).startswith('WATCHDOG alive'))
                for watchdog, iid in ((other.pid, IID), (pid, ''), ('', IID),
                                      (pid, 'i-0fedcba9876543210')):
                    self.assertTrue(check(after[0], watchdog, iid).startswith('WATCHDOG GONE'),
                                    (watchdog, iid))
                self.assertEqual(check(end[0], other.pid).strip(), 'watchdog stopped')
                self.assertIsNone(other.poll())             # not the watchdog: left alone
                self.assertTrue(alive(pid))
                self.assertEqual(check(end[0], pid).strip(), 'watchdog stopped')
                for _ in range(40):
                    if not alive(pid):
                        break
                    time.sleep(0.05)
                self.assertFalse(alive(pid))
            finally:
                other.kill()
                other.wait()
                stop_watchdog(d)


class Rehearsal(unittest.TestCase):
    """The rehearsal on the box (go B; perf/aws/README.md, section 9): the smoke at real sizes,
    then every case once at small sizes."""

    def test_the_session(self):
        rc, out = output(RUN + ['--mode', 'rehearsal'])
        self.assertEqual(rc, 0)
        self.assertIn('AFTER THE OWNER\'S GO B', out)
        self.assertIn('+210 minutes', out)
        self.assertIn('planned 3.0 h, hard stop 3.5 h', out)
        self.assertIn("go B's cap: $40", out)
        self.assertIn('scripts/vm-setup.sh --vm blobstore --perf --hugepages 9728', out)
        runs = perf_runs(out)
        self.assertEqual(runs[0][:3], ('perf/layouts/aws-stage-a.json', 'smoke', ['kernel']))
        self.assertIn('--save-resolved %s' % SAVED, runs[0][3])
        self.assertEqual(runs[1][:3], ('perf/layouts/aws-rehearsal.json', 'aws-reduced',
                                       ['kernel', 'kernel_slices4']))
        self.assertIn('--save-resolved %s' % REH_SAVED, runs[1][3])
        self.assertEqual(runs[2][:3], (SAVED, 'smoke', ['raw', 'stock', 'dnv_base']))
        pass2 = runs[3:]
        self.assertTrue(all(r[0] == REH_SAVED and r[1] == 'aws-reduced' for r in pass2))
        got = [r[2] for r in pass2]
        self.assertEqual(got, ORDER)                    # every case once, in the measured runs
        want = [c for c in aws_plan.case_names('aws-reduced')
                if c not in ('kernel', 'kernel_slices4')]
        self.assertEqual(sorted(c for r in got for c in r), sorted(want))
        # the hand-over: both saved layouts, by whole groups (the kit's --hand-over on each)
        h1 = out.index('--hand-over --layout %s' % SAVED)
        h2 = out.index('--hand-over --layout %s' % REH_SAVED)
        union = out.index('HAND=$(echo $HAND_1 $HAND_2 | tr')
        config = out.index("setup.sh config")
        self.assertTrue(out.index(runs[1][3]) < h1 < h2 < union < config < out.index(runs[2][3]))
        # measure-unclean's short form on the fifth drive, after pass 2; drive sanity after
        # pass 2's raw
        unclean = out.index('measure-unclean -- --quick --bases nvme,malloc --nvme-traddr '
                            '"$UNCLEAN" --nvme-blk4k    # U:')
        self.assertLess(out.index(pass2[-1][3]), unclean)
        raw = lines(out).index(pass2[0][3])
        self.assertTrue(lines(out)[raw + 1].startswith('python3 perf/aws/drive_sanity.py'))
        self.assertIn('a fail here is not a stop', lines(out)[raw + 1])
        self.assertIn('"jq -r \'.devices.unclean_traddr // empty\' %s"' % SAVED, out)
        # a time check before each run
        L = lines(out)
        for r in runs:
            i = L.index(r[3])
            self.assertTrue(L[i - 1].startswith('[ $(( $(date -u +%s) + '), L[i - 1])

    def test_planned_at_3_h(self):
        """The rehearsal is planned at 3 h, its hard stop 3.5 h and its cap $40
        (perf/aws/README.md, section 9), so that measure-unclean (U), its last run, keeps its
        place: by the printer's sums U starts about 147 minutes after the deadline is set, and a
        planned end at 2.5 h (150 minutes) would skip U after a delay of about 3 minutes. At 3 h
        the planned end is the time checks' own 30 minutes before the hard stop, and U's check
        lets it start until it can end there. The header's planned hours and planned cost and
        PLANNED_END follow the planned hours; the deadline, the cap's line and the time checks
        follow the hard stop. Run with bash: the PLANNED_END line, and U's time check at its
        start by the printer's sums, 15 minutes later, at the last minute its estimate allows,
        and a minute after it."""
        rc, out = output(RUN + ['--mode', 'rehearsal'])
        self.assertEqual(rc, 0)
        L = lines(out)
        self.assertIn('# Instance i4i.metal in us-east-1, planned 3.0 h, hard stop 3.5 h after '
                      'launch; no other type or region without the owner.', L)
        self.assertIn('# at 10.982 $/h (to be checked): $32.95 planned, $38.44 at the hard stop, '
                      'instance only; with the 100 GiB root volume, the IPv4 address and the '
                      'query: $33.00 planned, $38.50 at the hard stop', L)
        self.assertIn("# go B's cap: $40, which the hard stop's $38.50 stays within", L)
        self.assertIn("DEADLINE=$(date -u -d '+210 minutes' +%Y-%m-%dT%H:%M:%SZ)", L)
        planned = [ln for ln in L if ln.startswith('PLANNED_END=')]
        self.assertEqual(len(planned), 1)
        # the printer's sums: the fixed steps before U (the launch checklist 18 minutes, the
        # setup 30, the hand-over 5: the runbook's rehearsal section), then each run's time
        # check (its seconds less the 30 minutes)
        checks = [ln for ln in L if ln.startswith('[ $(( $(date -u +%s) + ')]
        u = [i for i, ln in enumerate(checks) if 'echo "TIME OK: U"' in ln]
        self.assertEqual(len(u), 1)
        secs = [int(re.match(r'\[ \$\(\( \$\(date -u \+%s\) \+ (\d+) \)\)', ln).group(1)) - 1800
                for ln in checks]
        self.assertEqual(u[0], 11)          # after K0, K1, P1 and pass 2's eight runs
        start = (18 + 30 + 5) * 60 + sum(secs[:u[0]])
        self.assertTrue(140 * 60 < start < 150 * 60, start / 60.0)
        last = 210 * 60 - 1800 - secs[u[0]]          # U ends 30 minutes before the hard stop
        with tempfile.TemporaryDirectory() as d:
            env = dict(os.environ, PATH=d + ':' + os.environ['PATH'], **fixed_clock(d))
            t0 = int(env['NOW'])
            env['DEADLINE'] = stamp(t0 + 210 * 60)
            r = subprocess.run(['bash', '-c', planned[0] + '\necho "$PLANNED_END"'], env=env,
                               capture_output=True, text=True, timeout=30)
            self.assertEqual(r.stdout.strip(), stamp(t0 + 180 * 60), r.stderr)
            env['PLANNED_END'] = r.stdout.strip()
            for at, ok in ((start, True), (start + 15 * 60, True), (last, True),
                           (last + 60, False)):
                env['NOW'] = str(t0 + at)
                r = subprocess.run(['bash', '-c', checks[u[0]]], env=env, capture_output=True,
                                   text=True, timeout=30)
                self.assertEqual(r.stdout.startswith('TIME OK: U'), ok,
                                 (at / 60.0, r.stdout + r.stderr))
                self.assertEqual(r.stdout.startswith('STOP: skip U'), not ok)

    def test_refusals(self):
        R = ['--run', 'abc', '--mode', 'rehearsal'] + BOX
        self.assertIn('at most 3.5 h', refused(R + ['--hard-stop', '4']))
        msg = refused(R + ['--price-per-hour', '11.5'])
        self.assertIn("go B's cap of $40", msg)
        self.assertIn('stop and ask the owner', msg)
        self.assertIn('another type needs the owner', refused(R + ['--instance-type',
                                                                   'i3en.metal']))


class SecondRehearsal(unittest.TestCase):
    """A second rehearsal (--mode rehearsal --runs; perf/aws/README.md, section 9): the raw case
    and the event cases at real size on the measured layout, what the first rehearsal's small
    sizes cannot show. The setup, K0 (it resolves and saves the measured layout), the hand-over
    of that layout's drives, then the runs named, in the measured run's order, printed as the
    measured run prints them; nothing else; a launch under a go B of its own."""

    R = ['--run', 'abc', '--mode', 'rehearsal'] + BOX

    def test_the_runs_named_and_nothing_else(self):
        rc, out = output(self.R + ['--runs', 'S5,S1', '--hours', '2.25', '--hard-stop', '2.75'])
        self.assertEqual(rc, 0)
        L = lines(out)
        self.assertIn('(a second rehearsal on the box: S1,S5 of the measured run at real size)',
                      L[0])
        self.assertIn("AFTER THE OWNER'S GO B", L[0])
        self.assertEqual([(lay, m, c) for lay, m, c, _ in perf_runs(out)], [
            ('perf/layouts/aws-stage-a.json', 'smoke', ['kernel']),
            (SAVED, 'aws-reduced', ['raw']),
            (SAVED, 'aws-reduced', ['x_failover', 'x_resync', 'x_unclean'])])
        self.assertIn('--save-resolved %s' % SAVED, perf_runs(out)[0][3])
        # S1's drive-sanity check, after the raw run, and not a stop here
        ds = [i for i, ln in enumerate(L) if ln.startswith('python3 perf/aws/drive_sanity.py')]
        self.assertEqual(len(ds), 1)
        raw = [i for i, ln in enumerate(L) if ln.startswith('scripts/vm-run.sh')
               and '--only raw ' in ln + ' ']
        self.assertGreater(ds[0], raw[0])
        self.assertIn('a fail here is not a stop', L[ds[0]])
        # one layout handed over, nothing of the first rehearsal
        self.assertTrue(any(ln.startswith('HAND=$(') and SAVED in ln for ln in L))
        self.assertFalse(any(ln.startswith('HAND_1=') for ln in L))
        self.assertNotIn('aws-rehearsal', out)
        self.assertNotIn('measure-unclean', ' '.join(ln for ln in L if not ln.startswith('#')))
        self.assertNotIn('kernel_slices4', ' '.join(r[3] for r in perf_runs(out)))
        self.assertIn('STOP RULE', out)
        # the time checks: each run's own
        for rid in ('K0', 'S1', 'S5'):
            self.assertTrue(any(ln.startswith('[ ') and 'TIME OK: %s"' % rid in ln for ln in L),
                            rid)
        self.assertFalse(any('TIME OK: S2"' in ln or 'TIME OK: K1"' in ln for ln in L))
        # each run as the measured run prints it: its time check right before it, then
        # the line for the progress log, the watchdog's and the timer's checks after it (S1's
        # drive-sanity line between); the refusal note before K0, the stop rule right after
        # K0's checks, the hand-over after the stop rule and before S1
        runs = [i for i, ln in enumerate(L) if ln.startswith('scripts/vm-run.sh')
                and ' perf -- ' in ln]
        self.assertEqual(len(runs), 3)
        for r, rid in zip(runs, ('K0', 'S1', 'S5')):
            self.assertTrue(L[r - 1].startswith('[ $(( $(date -u +%s)'), L[r - 1])
            self.assertIn('TIME OK: %s"' % rid, L[r - 1])
            after = L[r + 1:r + 7]
            self.assertTrue(any('a line in the progress log' in ln for ln in after), rid)
            self.assertTrue(any(ln.startswith(aws_plan.WATCHDOG_ALIVE) for ln in after), rid)
            self.assertTrue(any(ln.startswith('bash results/aws/abc/timer-check.sh')
                                for ln in after), rid)
        k0 = runs[0]
        self.assertIn("a refusal of fio's CPUs", L[k0 - 3])
        self.assertTrue(L[k0 + 4].startswith('# STOP RULE on the box, from K0 on:'), L[k0 + 4])
        hand = [i for i, ln in enumerate(L) if ln.startswith('HAND=$(')]
        self.assertEqual(len(hand), 1)
        self.assertTrue(k0 + 4 < hand[0] < runs[1] - 1)

    def test_without_runs_the_first_rehearsal(self):
        out = output(self.R)[1]
        self.assertIn('(the rehearsal on the box)', lines(out)[0])
        self.assertIn('aws-rehearsal', out)

    def test_refusals(self):
        self.assertIn('a second rehearsal only', refused(RUN + ['--runs', 'S1']))
        self.assertIn('a second rehearsal only', refused(['--run', 'abc'] + SMALL +
                                                         ['--runs', 'S1']))
        self.assertIn('at least one run', refused(self.R + ['--runs', ' , ']))
        msg = refused(self.R + ['--runs', 'S1,S6'])
        self.assertIn('--runs S6', msg)
        self.assertIn('S1, S2, S3, S4, S5, S7, S8, S9', msg)
        self.assertIn('at most 3.5 h', refused(self.R + ['--runs', 'S1', '--hard-stop', '4']))


class Measured(unittest.TestCase):
    """The measured run (go C): K0, K1, the hand-over, S1, the drive
    sanity check, S2 to S5, S6 measure-unclean, S7 to S9; a time check before each run, the
    progress log, the watchdog and the timer after each."""

    def test_the_order(self):
        rc, out = output(RUN)
        self.assertEqual(rc, 0)
        self.assertIn('planned 9.0 h, hard stop 10.0 h', out)
        self.assertIn('--matrix aws-reduced', out)
        L = lines(out)
        runs = perf_runs(out)
        self.assertEqual([r[2] for r in runs], [['kernel'], ['kernel', 'kernel_slices4']] + ORDER)
        self.assertEqual(runs[0][:2], ('perf/layouts/aws-stage-a.json', 'smoke'))
        self.assertTrue(all(r[0] == SAVED and r[1] == 'aws-reduced' for r in runs[1:]))
        notes = [r[3].split('    # ')[1].split()[0].rstrip(':') for r in runs]
        self.assertEqual(notes, ['K0', 'K1', 'S1', 'S2', 'S3', 'S4', 'S5', 'S7', 'S8', 'S9'])
        hand = out.index('--hand-over --layout %s' % SAVED)
        self.assertTrue(out.index(runs[1][3]) < hand < out.index(runs[2][3]))
        # the drive-sanity line right after S1's
        s1 = L.index(runs[2][3])
        self.assertTrue(L[s1 + 1].startswith('python3 perf/aws/drive_sanity.py "$(ls -1d '
                                             '"$DNV_RESULTS_DIR"/*-perf | tail -n 1)"'))
        self.assertIn('FAIL: collect, terminate, ask', L[s1 + 1])
        # measure-unclean (S6) between S5 and S7
        mu = [i for i, ln in enumerate(L) if ln.startswith('scripts/vm-run.sh --variant release '
                                                         'measure-unclean')]
        self.assertEqual(len(mu), 1)
        self.assertTrue(L.index(runs[6][3]) < mu[0] < L.index(runs[7][3]))
        self.assertIn('-- --bases nvme,malloc --nvme-traddr "$UNCLEAN" --nvme-blk4k    # S6:',
                      L[mu[0]])
        self.assertIn('# S6:', L[mu[0]])
        # before each run a time check; after each the progress log, the watchdog, the timer
        for i in [L.index(r[3]) for r in runs] + mu:
            self.assertTrue(L[i - 1].startswith('[ $(( $(date -u +%s) + '), L[i - 1])
            self.assertIn('STOP: skip', L[i - 1])
            self.assertIn('-le $(date -u -d "$DEADLINE" +%s)', L[i - 1])
            self.assertIn('-lt $(date -u -d "$PLANNED_END" +%s)', L[i - 1])
            tail = L[i + 1:i + 6]
            self.assertTrue(any('a line in the progress log' in t for t in tail), tail)
            self.assertTrue(any(t.startswith(aws_plan.WATCHDOG_ALIVE) for t in tail), tail)
            self.assertTrue(any(t.startswith('bash results/aws/abc/timer-check.sh') for t in tail))

    def test_the_estimates(self):
        """The time check's seconds: the run's estimate from the kit's matrix.plan, or the
        minutes --case-minutes gives, plus 30 minutes."""
        lay = aws_plan.layout_doc('perf/layouts/aws-stage-a.json')
        est = aws_plan.case_seconds(lay, 'aws-reduced')
        rc, out = output(RUN)
        L = lines(out)
        s2 = L.index([r[3] for r in perf_runs(out) if r[2] == ['stock', 'stock_forklvol']][0])
        want = int(round((est['stock'] + est['stock_forklvol']) / 60.0 * 60)) + 1800
        self.assertIn('[ $(( $(date -u +%%s) + %d )) -le' % want, L[s2 - 1])
        rc, out = output(RUN + ['--case-minutes', 'raw=69,stock=40,stock_forklvol=11,'
                          'smoke.kernel=4,measure-unclean=20'])
        L = lines(out)
        runs = perf_runs(out)
        self.assertIn('+ %d )) -le' % (69 * 60 + 1800), L[L.index(runs[2][3]) - 1])
        self.assertIn('+ %d )) -le' % (51 * 60 + 1800), L[L.index(runs[3][3]) - 1])
        self.assertIn('+ %d )) -le' % (4 * 60 + 1800), L[L.index(runs[0][3]) - 1])
        self.assertIn('measure-unclean, ~20 min', out)
        for bad in ('raw=abc', 'raw=0', 'nosuchcase=3', 'kernel'):
            self.assertIn('--case-minutes', refused(RUN + ['--case-minutes', bad]))

    def test_the_time_check_runs(self):
        """The printed time check, run with bash: TIME OK when the run ends 30 minutes before
        the deadline and the planned end has not passed; STOP otherwise."""
        rc, out = output(RUN + ['--case-minutes', 'raw=60'])
        L = lines(out)
        check = L[L.index(perf_runs(out)[2][3]) - 1]
        now = int(time.time())

        def stamp(t):
            return time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime(t))

        for deadline, planned, ok in ((now + 9000, now + 3600, True),      # 2.5 h left
                                      (now + 5000, now + 3600, False),     # 83 min left
                                      (now + 9000, now - 60, False)):      # the planned end
            env = dict(os.environ, DEADLINE=stamp(deadline), PLANNED_END=stamp(planned))
            r = subprocess.run(['bash', '-c', check], env=env, capture_output=True, text=True)
            self.assertEqual(r.stdout.startswith('TIME OK: S1'), ok, r.stdout + r.stderr)
            self.assertEqual(r.stdout.startswith('STOP: skip S1 (raw, ~60 min)'), not ok)

    def test_a_new_case_is_an_error(self):
        for case in ('dnv_newswitch', 'stock_new', 'x_new', 'raw_blk4k'):
            with self.assertRaises(aws_plan.PlanError):
                aws_plan.spdk_runs(aws_plan.case_names('aws-reduced') + [case])

    def test_refusals(self):
        self.assertIn('at most 10', refused(RUN + ['--hard-stop', '10.5']))
        msg = refused(['--run', 'abc', '--price-per-hour', '11.2'])
        self.assertIn("go C's cap of $112", msg)
        self.assertIn('another type needs the owner',
                      refused(RUN + ['--instance-type', 'i4i.2xlarge']))
        self.assertIn('--matrix', refused(RUN + ['--matrix', 'smoke']))
        rc, out = output(RUN)
        self.assertIn("go C's cap: $112", out)


class Session(unittest.TestCase):
    """Every session: the status wait's tries, the image id, the hand-over by whole IOMMU
    groups, the cost lines, the other zones when one has no capacity (perf/aws/README.md,
    section 4), the guard rails and the end."""

    def test_status_wait_three_tries(self):
        rc, out = output(RUN)
        self.assertIn('for i in 1 2 3; do aws ec2 wait instance-status-ok --instance-ids "$IID" '
                      '&& echo "status ok (try $i)" && break;', out)
        self.assertLess(out.index('wait instance-running'), out.index('wait instance-status-ok'))

    def test_image_id(self):
        """The same image every session (perf/aws/README.md, section 3): the SSM parameter's
        current image may be newer than the one the first session ran. The box's sessions
        require --image-id, and so does a small printout with S1 (a launch); only
        --image-from-ssm (the first session, or a new image once the recorded one can no longer
        be launched) reads the parameter. A printout without S1 launches nothing and needs
        neither."""
        small = ['--run', 'abc'] + SMALL_NO_IMAGE
        rc, out = output(small + ['--image-from-ssm'])
        self.assertEqual(rc, 0)
        self.assertIn('AMI=$(aws ssm get-parameter --name %s' % aws_plan.AMI_PARAM, out)
        self.assertIn('--image-from-ssm, the first session only: record the id in the progress '
                      'log; every later session names it with --image-id', out)
        for argv in (RUN, RUN + ['--mode', 'rehearsal'], ['--run', 'abc'] + SMALL,
                     small + IMAGE + ['--steps', 'S1,S2,S3']):
            rc, out = output(argv)
            self.assertEqual(rc, 0, argv)
            self.assertNotIn('ssm get-parameter', out)
            self.assertIn('AMI=ami-0bea84de378110048', out)
            self.assertIn('describe-images --image-ids "$AMI"', out)
        for steps in ('S5', 'S4,S7', 'S6'):                 # the running instance: no AMI
            rc, out = output(small + ['--steps', steps])
            self.assertEqual(rc, 0, steps)
            self.assertNotIn('AMI=', out)
        self.assertIn('--image-id', refused(RUN + ['--image-id', 'ubuntu-26.04']))
        for mode, go in (('rehearsal', 'B'), ('measured', 'C')):
            msg = refused(['--run', 'abc', '--mode', mode, '--price-per-hour', '10.982'])
            self.assertIn('--image-id: required for the %s (go %s)' % (mode, go), msg)
            self.assertIn('the same image every session', msg)
            msg = refused(['--run', 'abc', '--mode', mode, '--price-per-hour', '10.982',
                           '--image-from-ssm'])
            self.assertIn('--image-from-ssm: a small-instance session only', msg)
        for argv in (small, small + ['--self-terminate-test'], small + ['--steps', 'S1,S2,S3']):
            msg = refused(argv)
            self.assertIn('--image-id: required for a launch (S1)', msg, argv)
            self.assertIn('--image-from-ssm', msg)
        self.assertIn('not both', refused(['--run', 'abc'] + SMALL + ['--image-from-ssm']))
        self.assertIn('launches nothing', refused(small + ['--image-from-ssm', '--steps', 'S5']))

    def test_hand_over_by_whole_groups(self):
        rc, out = output(RUN)
        self.assertIn('HAND=$(ssh $DNV_SSH_OPTS "$DNV_TEST_VM" "cd $STAGE && python3 -B '
                      'dnv/perf/run_perf.py --hand-over --layout %s") || { HAND=; echo "STOP: '
                      'the kit refused the hand-over' % SAVED, out)
        self.assertIn('"cd $STAGE && sudo python3 -B dnv/perf/run_perf.py --resolve-only',
                      output(['--run', 'abc'] + SMALL)[1])
        self.assertIn('echo "HAND=\'$HAND\'" >> results/aws/abc/resources.env', out)
        self.assertIn('$STAGE/scripts/setup.sh status', out)
        # the stage where vm-run.sh deploys it: DNV_VM_DIR/stages/<the stage's name>
        self.assertIn('STAGE=${DNV_VM_DIR:-/var/tmp/dnv-spdk-prototype}/stages/$(sed -n '
                      '\'s/^DNV_STAGE_NAME=//p\' build-rel/stage-dnv/dnv/stage.env)', out)
        self.assertLess(out.index('--class perf preflight'), out.index('STAGE='))

    def test_cost_lines(self):
        rc, out = output(RUN)
        self.assertIn('# at 10.982 $/h (to be checked): $98.84 planned, $109.82 at the hard '
                      'stop, instance only; with the 100 GiB root volume, the IPv4 address and '
                      'the query: $98.99 planned, $109.99 at the hard stop', out)
        self.assertIn('awk -v s="$S" -v p=10.9820 -v g=100 ', out)
        self.assertIn('aws ce get-cost-and-usage --region us-east-1 --time-period', out)
        self.assertIn('--group-by Type=DIMENSION,Key=SERVICE', out)
        self.assertEqual(out.count('aws ce get-cost-and-usage'), 1)

    def test_no_capacity_tries_the_other_zones(self):
        """The zones (perf/aws/README.md, section 4): those of the type's offerings one by one,
        only on a capacity error; never another type or region; each launch idempotent within
        its zone."""
        rc, out = output(RUN)
        self.assertIn('ZONES=$(aws ec2 describe-instance-type-offerings --location-type '
                      'availability-zone --filters Name=instance-type,Values=i4i.metal', out)
        loop = out.split('IID=; for AZ in $ZONES; do\n')[1].split('\ndone;')[0]
        self.assertIn('IID=$(aws ec2 run-instances', loop)
        self.assertIn('--client-token "dnv-perf-abc-$AZ-$(date -u -d "$DEADLINE" +%s)"', loop)
        self.assertIn('grep -q InsufficientInstanceCapacity', loop)
        self.assertIn('break', loop)
        self.assertIn('STOP: no zone had room: ask the owner', out)
        self.assertNotIn('i3en', out)
        self.assertNotIn('c6id', out)
        self.assertEqual(out.count('--instance-types i4i.metal'), 1)

    def test_nothing_left_and_the_watchdog(self):
        rc, out = output(RUN)
        self.assertIn('Name=tag:Project,Values=dnv-perf', out)
        self.assertIn('empty in every enabled region', out)
        self.assertIn('watchdog stopped', out)
        self.assertIn('key file removed', out)
        self.assertIn('< /dev/null >> results/aws/abc/watchdog.log 2>&1 & ', out)
        self.assertIn(aws_plan.WATCHDOG_ALIVE + ' && echo "WATCHDOG alive"', out)
        self.assertNotIn('kill -0', out)
        self.assertIn('HttpTokens=required', out)
        self.assertLess(out.index('terminate-instances --instance-ids "$IID"'),
                        out.index('describe-volumes'))

    def test_every_session_parses_as_shell(self):
        """The printed commands of every session, read as one bash script, parse (bash -n): no
        quote or heredoc left open."""
        for argv in (SMALL, SMALL + ['--self-terminate-test'], SMALL + ['--steps', 'S5'],
                     ['--mode', 'rehearsal'] + BOX, BOX,
                     ['--mode', 'rehearsal', '--runs', 'S1,S5', '--hours', '2.25',
                      '--hard-stop', '2.75'] + BOX,
                     ['--image-id', 'ami-0bea84de378110048', '--deadline-utc',
                      '2026-12-15T22:00:00Z'] + BOX):
            rc, out = output(['--run', 'abc', '--my-ipv4', '203.0.113.7'] + argv)
            self.assertEqual(rc, 0, argv)
            r = subprocess.run(['bash', '-n'], input=out, text=True, capture_output=True)
            self.assertEqual(r.returncode, 0, (argv, r.stderr))

    def test_resources_are_recorded_for_a_later_shell(self):
        rc, out = output(RUN)
        for name in ('ZONES', 'AMI', 'SG', 'IID', 'IP', 'LAUNCH', 'WATCHDOG', 'STAGE', 'HAND',
                     'UNCLEAN', 'TERMINATED_AT', 'VPC'):
            self.assertIn('"%s=\'$%s\'"' % (name, name), out)
        self.assertIn('"DEADLINE_CAL=\'$DEADLINE_CAL\'"', out)
        self.assertIn('"PLANNED_END=$PLANNED_END"', out)
        # recorded on the line after it is set; the rehearsal's two hand-over lists each, as
        # their union is
        for argv, names in ((RUN, ('AMI', 'HAND')), (['--run', 'abc'] + SMALL, ('AMI', 'HAND')),
                            (RUN + ['--mode', 'rehearsal'], ('AMI', 'HAND_1', 'HAND_2', 'HAND'))):
            L = lines(output(argv)[1])
            for name in names:
                k = [i for i, ln in enumerate(L) if ln.startswith(name + '=') or (
                    name == 'HAND' and ln.startswith('if [ -n "$HAND_1" ]'))]
                self.assertEqual(len(k), 1, (argv, name))
                self.assertEqual(L[k[0] + 1], 'echo "%s=\'$%s\'" >> results/aws/abc/resources.env'
                                 % (name, name), (argv, name))

    def test_a_new_shell_has_the_region_and_the_price(self):
        """Most aws calls name no --region, and after a restart every call is a new shell:
        resources.env exports the region, so that the nothing-left checks do not ask the
        profile's default region, and step 13's cost line holds the price itself. The header's
        lines run with bash, then a new shell with only resources.env (and the times the
        session recorded) gets both."""
        L = lines(output(RUN)[1])
        head = [ln for ln in L if ln.startswith(('mkdir -p results/aws/abc ', 'export AWS_REGION',
                                                 "echo 'export AWS_REGION"))]
        self.assertEqual(len(head), 3)
        cost = [ln for ln in L if ln.startswith('S=$((')]
        self.assertEqual(len(cost), 1)
        env = {k: v for k, v in os.environ.items() if not k.startswith('AWS_')}
        with tempfile.TemporaryDirectory() as d:
            r = subprocess.run(['bash', '-c', '\n'.join(head)], cwd=d, env=env,
                               capture_output=True, text=True, timeout=30)
            self.assertEqual(r.returncode, 0, r.stderr)
            with open(os.path.join(d, 'results', 'aws', 'abc', 'resources.env'), 'a') as f:
                f.write("LAUNCH='2026-12-15T12:00:00Z'\nTERMINATED_AT='2026-12-15T13:00:00Z'\n")
            r = subprocess.run(['bash', '-c', '. results/aws/abc/resources.env; echo '
                                '"$AWS_REGION $AWS_DEFAULT_REGION"; ' + cost[0]], cwd=d, env=env,
                               capture_output=True, text=True, timeout=30)
        out = r.stdout.splitlines()
        self.assertEqual(out[0], 'us-east-1 us-east-1', r.stderr)
        self.assertTrue(out[1].startswith('1.000 h: $10.98 instance + $0.01 root volume'),
                        r.stdout + r.stderr)


UNCLEAN_LOAD = os.path.join(AWS_DIR, '..', 'unclean_load.py')


def unclean_load_options():
    """The options perf/unclean_load.py's argparse defines (its add_argument calls, read from
    its source)."""
    with open(UNCLEAN_LOAD) as f:
        tree = ast.parse(f.read(), UNCLEAN_LOAD)
    out = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Call) and getattr(node.func, 'attr', None) == 'add_argument':
            out.update(a.value for a in node.args if isinstance(a, ast.Constant)
                       and isinstance(a.value, str) and a.value.startswith('-'))
    return out


class MeasureUncleanOptions(unittest.TestCase):
    """Every option the printer prints for measure-unclean is one unclean_load.py defines: an
    unknown one would stop S5b, the rehearsal's U and the measured run's S6 at once on
    argparse's "unrecognized arguments"."""

    def printed(self):
        """The command part of every printed measure-unclean line (small, rehearsal, measured)."""
        out = []
        for argv in (['--run', 'abc'] + SMALL, RUN + ['--mode', 'rehearsal'], RUN):
            out += [ln for ln in lines(output(argv)[1])
                    if ln.startswith('scripts/vm-run.sh') and ' measure-unclean -- ' in ln]
        self.assertEqual(len(out), 3)
        return out

    def test_every_option_printed_is_unclean_loads(self):
        opts = unclean_load_options()
        for o in ('--quick', '--bases', '--nvme-traddr'):
            self.assertIn(o, opts)                      # the reading of its source works
        for ln in self.printed():
            cmd = ln.split('    #')[0].split(' measure-unclean -- ')[1]
            for w in shlex.split(cmd):
                if w.startswith('-'):
                    self.assertIn(w, opts, ln)

    def test_the_adapters_option(self):
        """A blk4k drive (all three sessions' layouts) gets UNCLEAN_BLK4K_OPTION; while it is
        None, the line passes no option for the adapter and says so; once unclean_load.py
        defines an option that names blk4k, this fails until the printer passes it."""
        named = sorted(o for o in unclean_load_options() if 'blk4k' in o)
        opt = aws_plan.UNCLEAN_BLK4K_OPTION
        if opt is None:
            self.assertEqual(named, [], 'perf/unclean_load.py defines %s now: set '
                             'aws_plan.UNCLEAN_BLK4K_OPTION, so that its nvme base on a blk4k '
                             'drive gets it' % ', '.join(named))
            for ln in self.printed():
                self.assertNotIn('blk4k', ln.split('    #')[0])
                self.assertIn('which unclean_load.py has no option for yet', ln)
        else:
            self.assertIn(opt, named)
            for ln in self.printed():
                self.assertIn(' %s' % opt, ln.split('    #')[0])
                self.assertIn('its nvme base under dnv_blk4k (%s)' % opt, ln)

    def test_the_fallback_for_no_such_drive_runs(self):
        """Each line's note for an empty drive variable ("$X empty (no
        such drive): --bases ..., without ..."), applied as written, gives arguments that
        unclean_load.py --plan takes (exit 0); the line as printed with the variable empty does
        not (exit 2: --nvme-blk4k without the base nvme), so the note must say what to drop."""
        note = re.compile(r'\$(\w+) empty \(no such drive\): --bases (\S+), without (.+)$')

        def plan(words):
            return subprocess.run([sys.executable, '-B', UNCLEAN_LOAD, '--plan'] + words,
                                  stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        for ln in self.printed():
            cmd, comment = ln.split('    #', 1)
            m = note.search(comment)
            self.assertIsNotNone(m, ln)
            var, bases, drop = m.group(1), m.group(2), m.group(3).split(' and ')
            words = shlex.split(cmd.split(' measure-unclean -- ')[1].replace('"$%s"' % var,
                                                                               "''"))
            r = plan(words)
            self.assertEqual(r.returncode, 2, (words, r.stderr))
            out, i = [], 0
            while i < len(words):
                w = words[i]
                if w == '--bases':
                    out += [w, bases]
                    i += 2
                elif w in drop:
                    i += 2 if w == '--nvme-traddr' else 1
                else:
                    out.append(w)
                    i += 1
            self.assertIn('--nvme-traddr', drop)
            self.assertEqual([w for w in out if 'nvme' in w], [], out)
            r = plan(out)
            self.assertEqual(r.returncode, 0, (out, r.stderr))


SSH = 'ssh $DNV_SSH_OPTS "$DNV_TEST_VM"'
SSH_ENV = {'DNV_SSH_OPTS': '-i /k/id_ed25519 -o IdentitiesOnly=yes -o UserKnownHostsFile=/k/kh',
           'DNV_TEST_VM': 'ubuntu@192.0.2.1', 'STAGE': '/st/stages/s1',
           'HAND': '0000:00:1e.0 0000:00:1f.0'}
# ssh as the remote side sees it: the options of DNV_SSH_OPTS and the host left out, the
# command's words joined with blanks (as ssh joins them), that line run by a shell
REMOTE_SSH = ('#!/bin/sh\nwhile [ $# -gt 0 ]; do case $1 in -i|-o) shift 2 ;; *) break ;; esac; '
              'done\nshift\nexec bash -c "$*"\n')


def ssh_commands(text):
    """Each ssh command of the printed text, from SSH to the end of its simple command: an
    unquoted |, ;, &, ), <, > or newline, or a comment (quotes may span lines: the timer
    check). An SSH inside a comment line is left out."""
    out, start = [], 0
    while True:
        i = text.find(SSH, start)
        if i < 0:
            return out
        if text[text.rfind('\n', 0, i) + 1:i].lstrip().startswith('#'):
            start = i + 1
            continue
        j, quote = i + len(SSH), None
        while j < len(text):
            c = text[j]
            if quote == "'":
                quote = None if c == "'" else quote
            elif quote == '"':
                if c == '\\':
                    j += 1
                elif c == '"':
                    quote = None
            elif c in '\'"':
                quote = c
            elif c == '\\':
                j += 1
            elif c in '|;&)<>\n' or (c == '#' and text[j - 1] in ' \t'):
                break
            j += 1
        out.append(text[i:j].rstrip())
        start = j


class ThroughSsh(unittest.TestCase):
    """The printed remote commands, checked for what the machine's shell makes of them, not
    only for local parsing (bash -n): ssh joins the words after the host with blanks and the
    remote shell splits that line again, so a jq filter quoted once for the local shell only
    would arrive cut up (DRIVE empty after a syntax error, UNCLEAN "null")."""

    def bindir(self, d, ssh, jq_out='0000:00:1f.0'):
        b = os.path.join(d, 'bin')
        os.mkdir(b)
        jq = ('#!%s\nimport json, os, sys\nwith open(os.path.join(%r, "jq.args"), "a") as f:\n'
              '    f.write(json.dumps(sys.argv[1:]) + "\\n")\nprint(%r)\n'
              % (sys.executable, d, jq_out))
        for name, body in (('ssh', ssh), ('jq', jq)):
            with open(os.path.join(b, name), 'w') as f:
                f.write(body)
            os.chmod(os.path.join(b, name), 0o755)
        return dict(os.environ, PATH=b + os.pathsep + os.environ.get('PATH', ''), **SSH_ENV)

    def test_the_jq_lines_reach_jq_whole(self):
        """The UNCLEAN line (measured run, rehearsal) and S5's DRIVE line, run with bash against
        an ssh that joins its words and runs them with bash -c: jq gets its filter as one word,
        and the variable the stub's answer."""
        for argv, var, flt, saved in (
                (RUN, 'UNCLEAN', aws_plan.UNCLEAN_FILTER, SAVED),
                (RUN + ['--mode', 'rehearsal'], 'UNCLEAN', aws_plan.UNCLEAN_FILTER, SAVED),
                (['--run', 'abc'] + SMALL, 'DRIVE', aws_plan.DRIVE_FILTER, DRIVE_SAVED)):
            rc, out = output(argv)
            line = [ln for ln in lines(out) if ln.startswith(var + '=$(')]
            self.assertEqual(len(line), 1, (argv, var))
            with tempfile.TemporaryDirectory() as d:
                env = self.bindir(d, REMOTE_SSH)
                r = subprocess.run(['bash', '-c', '%s\nprintf "%%s" "$%s"' % (line[0], var)],
                                   env=env, capture_output=True, text=True, timeout=30)
                self.assertEqual(r.stderr, '', (var, r.stderr))
                self.assertEqual(r.stdout, '0000:00:1f.0', (var, line[0]))
                with open(os.path.join(d, 'jq.args')) as f:
                    self.assertEqual([json.loads(x) for x in f], [['-r', flt, saved]], var)

    def test_every_ssh_command_survives_the_remote_shell(self):
        """Every ssh command of every session, run with bash against an ssh that records the
        words it was given: one word (a command line for the remote shell, quoted as a whole),
        or several of which none holds a blank or a character the remote shell would read
        (a quote, |, $, a glob ...)."""
        special = re.compile(r'[\s|&;()<>\'"$`*?\[\]{}~#\\!]')
        record = ('#!%s\nimport json, os, sys\na = sys.argv[1:]\nwhile a and a[0] in ("-i", '
                  '"-o"):\n    a = a[2:]\nwith open(os.environ["SSH_LOG"], "a") as f:\n'
                  '    f.write(json.dumps(a[1:]) + "\\n")\n' % sys.executable)
        for argv in (RUN, RUN + ['--mode', 'rehearsal'], ['--run', 'abc'] + SMALL,
                     ['--run', 'abc'] + SMALL + ['--self-terminate-test'],
                     ['--run', 'abc'] + SMALL + ['--steps', 'S5']):
            rc, out = output(argv)
            cmds = ssh_commands(out)
            self.assertGreater(len(cmds), 5, argv)
            with tempfile.TemporaryDirectory() as d:
                env = self.bindir(d, record)
                env['SSH_LOG'] = os.path.join(d, 'ssh.log')
                for c in cmds:
                    r = subprocess.run(['bash', '-c', c], env=env, capture_output=True,
                                       text=True, timeout=30)
                    self.assertEqual(r.returncode, 0, (c, r.stderr))
                with open(env['SSH_LOG']) as f:
                    calls = [json.loads(x) for x in f]
            self.assertEqual(len(calls), len(cmds), argv)
            for c, words in zip(cmds, calls):
                self.assertTrue(words, c)
                self.assertTrue(len(words) == 1 or not [w for w in words if special.search(w)],
                                (c, words))

    # ssh for the hand-over: the kit's --hand-over answers from HAND_ANSWERS ({layout: [rc,
    # stdout]}); every other command is logged to SSH_LOG and succeeds
    HAND_SSH = ('#!%s\nimport json, os, re, sys\na = sys.argv[1:]\nwhile a and a[0] in ("-i", '
                '"-o"):\n    a = a[2:]\nline = " ".join(a[1:])\nm = re.search(r"--hand-over '
                '--layout (\\S+)", line)\nif m:\n    rc, text = json.loads(os.environ['
                '"HAND_ANSWERS"])[m.group(1)]\n    sys.stdout.write(text)\n    sys.exit(rc)\n'
                'with open(os.environ["SSH_LOG"], "a") as f:\n    f.write(line + "\\n")\n'
                % sys.executable)

    def hand_over(self, argv, answers, first='HAND', last='setup.sh config', env=None,
                  shells=False):
        """The printed lines from the first hand-over line to the line holding last, run with
        bash against HAND_SSH: (what the machine was asked, stdout). shells: each line, with
        the line after it that records its variable, in a shell of its own that reads
        resources.env first (the run thread's calls)."""
        L = lines(output(argv)[1])
        j = [k for k, ln in enumerate(L) if last in ln][0]
        i = j if first is None else [k for k, ln in enumerate(L) if ln.startswith(first)][0]
        self.assertLessEqual(i, j)
        with tempfile.TemporaryDirectory() as d:
            os.makedirs(os.path.join(d, 'results', 'aws', 'abc'))
            e = self.bindir(d, self.HAND_SSH)
            e.update(SSH_LOG=os.path.join(d, 'ssh.log'), HAND_ANSWERS=json.dumps(answers),
                     **(env or {}))
            stdout, parts = '', []
            for ln in L[i:j + 1]:
                if shells and parts and ln.startswith('echo "') and ln.endswith(
                        '>> results/aws/abc/resources.env'):
                    parts[-1] += '\n' + ln
                else:
                    parts.append(ln)
            for part in (parts if shells else ['\n'.join(L[i:j + 1])]):
                if shells:
                    part = '. results/aws/abc/resources.env 2> /dev/null; ' + part
                r = subprocess.run(['bash', '-c', part], cwd=d, env=e,
                                   capture_output=True, text=True, timeout=30)
                stdout += r.stdout
            log = os.path.join(d, 'ssh.log')
            asked = []
            if os.path.exists(log):
                with open(log) as f:
                    asked = f.read().splitlines()
        return asked, stdout

    def test_a_refused_hand_over_binds_nothing(self):
        """A refused hand-over leaves HAND empty, and SPDK's setup.sh reads PCI_ALLOWED='' as
        "bind every device" (pci_can_use): setup.sh config runs only with a list of PCI
        addresses. A refusal, an answer that is not such a list, or an unreachable machine
        prints STOP and asks the machine nothing more; in the rehearsal one refusal of the two
        stops both."""
        ok1, ok2 = '0000:00:1e.0 0000:00:1f.0', '0000:00:1f.0 0000:00:1d.0'
        config = "sudo env PCI_ALLOWED='%s' /st/stages/s1/scripts/setup.sh config"
        for argv, files in ((RUN, [SAVED]), (['--run', 'abc'] + SMALL, [DRIVE_SAVED])):
            asked, out = self.hand_over(argv, {files[0]: [0, ok1 + '\n']})
            self.assertEqual(asked, [config % ok1], out)
            for rc, text in ((2, ''), (255, ''), (0, ''), (0, '   \n'),
                             (0, 'Traceback (most recent call last):\n'),
                             (0, ok1 + ' warning: something\n')):
                asked, out = self.hand_over(argv, {files[0]: [rc, text]})
                self.assertEqual(asked, [], (argv, rc, text))
                self.assertIn('STOP:', out)
        reh = RUN + ['--mode', 'rehearsal']
        asked, out = self.hand_over(reh, {SAVED: [0, ok1 + '\n'], REH_SAVED: [0, ok2 + '\n']})
        self.assertEqual(asked, [config % '0000:00:1d.0 0000:00:1e.0 0000:00:1f.0 '])
        # each line in a shell of its own (the run thread's calls) with only resources.env:
        # HAND_1 and HAND_2 are recorded there, so that the union line does not say "a
        # hand-over above was refused" and stop a healthy rehearsal
        asked, out = self.hand_over(reh, {SAVED: [0, ok1 + '\n'], REH_SAVED: [0, ok2 + '\n']},
                                    shells=True)
        self.assertEqual(asked, [config % '0000:00:1d.0 0000:00:1e.0 0000:00:1f.0 '], out)
        self.assertNotIn('STOP', out)
        for a1, a2 in (([2, ''], [0, ok2]), ([0, ok1], [2, '']), ([2, ''], [2, ''])):
            asked, out = self.hand_over(reh, {SAVED: a1, REH_SAVED: a2})
            self.assertEqual(asked, [], (a1, a2))
            self.assertIn('STOP: a hand-over above was refused', out)

    def test_the_hand_back_needs_the_list_too(self):
        reset = "sudo env PCI_ALLOWED='%s' /st/stages/s1/scripts/setup.sh reset"
        argv = ['--run', 'abc'] + SMALL
        for hand, want in (('0000:00:1f.0', [reset % '0000:00:1f.0']), ('', []), ('x y', [])):
            asked, out = self.hand_over(argv, {}, first=None, last='setup.sh reset',
                                        env={'HAND': hand})
            self.assertEqual(asked, want, hand)
            if not want:
                self.assertIn('nothing was handed to SPDK', out)

    def test_the_old_form_is_caught(self):
        """The check above fails on the old form: a jq filter quoted for the local shell
        only."""
        old = SSH + " jq -r '.devices.unclean_traddr // empty' " + SAVED
        self.assertEqual(ssh_commands('UNCLEAN=$(%s)    # x\n' % old), [old])
        words = shlex.split(old)[3:]
        self.assertGreater(len(words), 1)
        self.assertTrue([w for w in words if re.search(r'\s', w)])


if __name__ == '__main__':
    unittest.main()
