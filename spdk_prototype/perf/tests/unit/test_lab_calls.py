# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""A static check of the kit's calls into the lab and the mirror harness: the kit adapts to the
lab (perf/README.md, "Working choices"), so a call written against one form of the lab and run
on another is a TypeError or an AttributeError only when its line runs, on the lane or on the
AWS box. This test reads the kit's sources (dnvperf/, run_perf.py, unclean_load.py) and
checks, on the build host:

- every module.name the kit reads, where module is a lab module it imports (from dnvlab import x
  [as y], at the module's top or inside the function that uses it) or a module of the harness
  and python/ (import common, spdk_proc, dnv_lane, dnv_rpc), names something of that module,
  and a call of it binds to its signature (the number of positional arguments, the keyword
  names); module.Class.method(...) the same through the class;
- every attribute the kit reads on a lab object (RECEIVERS names the class of each receiver as
  the kit's stacks write it: w and self.w a world.World, kh a host.KernelHost, r a
  model.Record, p a model.Pool, ...) names a method, a property, a class attribute, a dataclass
  field or an attribute the class's code assigns to self, and a method call binds;
- extended.py's capability table (CAPS), through which the kit calls the lab's flows, is
  checked in test_extended.py: every function the lab has binds to the kit's call, and every
  call of extended.py is one of the table's.

Calls with *args or **kwargs are not judged; a builtin without a signature is trusted. No
socket, no SPDK."""

import ast
import dataclasses
import importlib
import inspect
import os
import sys
import textwrap
import unittest

sys.dont_write_bytecode = True
PERF_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
sys.path.insert(0, PERF_DIR)

import dnvperf  # noqa: E402,F401  (puts python/, lab/ and the mirror harness on sys.path)

OUTSIDE = ('common', 'checker', 'sbdecode', 'dnv_rpc', 'spdk_proc', 'dnv_lane')

# {source file (relative to perf/): {receiver: 'module.Class'}}: a receiver is a name or a
# dotted path as the file writes it; a class is dnvlab's ('world.World') or the harness's
# ('spdk_proc.SpdkProc')
_W, _R, _CL = 'world.World', 'model.Record', 'rpc.RecordingClient'
_KH = 'host.KernelHost'
RECEIVERS = {
    'dnvperf/stacks/common.py': {
        'self.w': _W, 'self.w.record': _R, 'kh': _KH, 'self.kh': _KH, 'cl': _CL,
    },
    'dnvperf/stacks/dnv.py': {
        'w': _W, 'self.w': _W, 'w.record': _R, 'self.w.record': _R, 'r': _R,
        'p': 'model.Pool', 'self.pool': 'model.Pool', 'g': 'model.Group', 'lg': 'model.Leg',
        'cl': _CL, 'kh': _KH, 'self.kh': _KH, 'proc': 'spdk_proc.SpdkProc',
        'w.rpc_log(pc)': 'rpc.RpcLog',
    },
    'dnvperf/extended.py': {
        'w': _W, 'w.record': _R, 'r': _R, 'p': 'model.Pool', 'leg': 'model.Leg',
        'new': 'model.Leg', 'a': 'cn.CnAgent', '_agent(w, pc)': 'cn.CnAgent',
        'w.rpc_log(pc)': 'rpc.RpcLog',
    },
    'dnvperf/stacks/stock.py': {
        'w': _W, 'self.w': _W, 'w.record': _R, 'self.w.record': _R, 'r': _R,
        'p': 'model.Pool', 'self.pool': 'model.Pool', 'g': 'model.Group', 'lg': 'model.Leg',
        'd': 'model.Dn', 'c': _CL, 'self.c': _CL, 'proc': 'spdk_proc.SpdkProc',
        'spec': 'world.Spec', 'w.args': None,
    },
    'dnvperf/stacks/raw.py': {
        'w': _W, 'self.w': _W, 'w.record': _R, 'c': _CL, 'disk': 'model.Disk', 'self.kh': _KH,
    },
    'dnvperf/stacks/kstack.py': {
        'self.w': _W,
    },
}


def sources():
    """The kit's Python files that run on a test machine, relative to perf/."""
    out = ['run_perf.py', 'unclean_load.py']
    for root, _dirs, files in os.walk(os.path.join(PERF_DIR, 'dnvperf')):
        for f in sorted(files):
            if f.endswith('.py'):
                out.append(os.path.relpath(os.path.join(root, f), PERF_DIR).replace(os.sep, '/'))
    return sorted(out)


def _import_names(stmt):
    """{name bound: ('module', module name) or ('object', module name, attribute)} of one
    import statement, for the lab's and the harness's modules only."""
    out = {}
    if isinstance(stmt, ast.ImportFrom) and stmt.level == 0 and stmt.module == 'dnvlab':
        for a in stmt.names:
            mod = 'dnvlab.' + a.name
            try:
                importlib.import_module(mod)
                out[a.asname or a.name] = ('module', mod)
            except ImportError:
                out[a.asname or a.name] = ('object', 'dnvlab', a.name)
    elif isinstance(stmt, ast.ImportFrom) and stmt.level == 0 and stmt.module in OUTSIDE:
        for a in stmt.names:
            out[a.asname or a.name] = ('object', stmt.module, a.name)
    elif isinstance(stmt, ast.Import):
        for a in stmt.names:
            if a.name in OUTSIDE:
                out[a.asname or a.name] = ('module', a.name)
    return out


def _functions(tree):
    return [n for n in ast.walk(tree) if isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef))]


def scoped_aliases(tree):
    """{id(node): {name: binding}} for every node of tree: the module's top-level imports, then
    those of every function around the node (an import inside a function binds there)."""
    top = {}
    for stmt in ast.walk(tree):
        if isinstance(stmt, (ast.Import, ast.ImportFrom)):
            top_level = True
            for f in _functions(tree):
                if any(stmt is x for x in ast.walk(f)):
                    top_level = False
                    break
            if top_level:
                top.update(_import_names(stmt))
    out = {}

    def walk(n, al):
        if isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef)):
            al = dict(al)
            for x in ast.walk(n):
                if isinstance(x, (ast.Import, ast.ImportFrom)):
                    al.update(_import_names(x))
        out[id(n)] = al
        for ch in ast.iter_child_nodes(n):
            walk(ch, al)
    walk(tree, top)
    return out


def _bind(fn, call, lead=()):
    """'' if call binds to fn's signature (lead: arguments before the call's own), else why."""
    if any(isinstance(a, ast.Starred) for a in call.args) or \
            any(k.arg is None for k in call.keywords):
        return ''
    try:
        sig = inspect.signature(fn)
    except (TypeError, ValueError):
        return ''
    try:
        sig.bind(*(list(lead) + [None] * len(call.args)), **{k.arg: None for k in call.keywords})
    except TypeError as e:
        return '%s%s: %s' % (getattr(fn, '__name__', fn), sig, e)
    return ''


def _callable_target(obj, attr=None):
    """(function, lead) for a call of obj (a function or a class) or of obj.attr (a method of
    a class); None if nothing to judge."""
    if attr is None:
        if inspect.isclass(obj):
            return obj.__init__, [None]
        return (obj, []) if callable(obj) else None
    st = inspect.getattr_static(obj, attr, None)
    if isinstance(st, staticmethod):
        return st.__func__, []
    if isinstance(st, classmethod):
        return getattr(obj, attr), []
    if inspect.isfunction(st):
        return st, [None] if inspect.isclass(obj) else []
    return None


def _resolve(binding):
    if binding[0] == 'module':
        return importlib.import_module(binding[1])
    mod = importlib.import_module(binding[1])
    return getattr(mod, binding[2], None)


def module_problems(source, name='<file>'):
    """[text] of the kit's reads of name.attr (and name.Class.attr) on the lab's and the
    harness's modules that name nothing there, and of the calls that do not bind; and of
    direct calls of an object imported from them (SpdkProc(...), check(...))."""
    tree = ast.parse(source)
    scope = scoped_aliases(tree)
    calls = {id(n.func): n for n in ast.walk(tree) if isinstance(n, ast.Call)}
    out = []
    for n in ast.walk(tree):
        al = scope.get(id(n), {})
        if isinstance(n, ast.Name) and isinstance(n.ctx, ast.Load) and n.id in al \
                and al[n.id][0] == 'object':
            obj = _resolve(al[n.id])
            if obj is None:
                out.append('%s:%d: %s has no %s' % (name, n.lineno, al[n.id][1], al[n.id][2]))
                continue
            call = calls.get(id(n))
            tgt = _callable_target(obj) if call is not None else None
            why = _bind(tgt[0], call, tgt[1]) if tgt else ''
            if why:
                out.append('%s:%d: %s' % (name, n.lineno, why))
            continue
        if not (isinstance(n, ast.Attribute) and isinstance(n.ctx, ast.Load)):
            continue
        base = n.value
        if isinstance(base, ast.Name) and base.id in al and al[base.id][0] == 'module':
            mod = _resolve(al[base.id])
            if not hasattr(mod, n.attr):
                out.append('%s:%d: %s has no %s' % (name, n.lineno, al[base.id][1], n.attr))
                continue
            call = calls.get(id(n))
            if call is None:
                continue
            tgt = _callable_target(getattr(mod, n.attr))
            why = _bind(tgt[0], call, tgt[1]) if tgt else ''
            if why:
                out.append('%s:%d: %s.%s' % (name, n.lineno, al[base.id][1], why))
        elif (isinstance(base, ast.Attribute) and isinstance(base.value, ast.Name)
              and base.value.id in al and al[base.value.id][0] == 'module'):
            mod = _resolve(al[base.value.id])
            cls = getattr(mod, base.attr, None)
            if not inspect.isclass(cls):
                continue            # reported (or judged) at base's own read
            if inspect.getattr_static(cls, n.attr, None) is None:
                out.append('%s:%d: %s.%s has no %s' % (name, n.lineno, al[base.value.id][1],
                                                        base.attr, n.attr))
                continue
            call = calls.get(id(n))
            tgt = _callable_target(cls, n.attr) if call is not None else None
            if tgt is not None and tgt[1] == [None]:
                tgt = None          # an unbound method read through the class: not judged
            why = _bind(tgt[0], call, tgt[1]) if tgt else ''
            if why:
                out.append('%s:%d: %s.%s' % (name, n.lineno, base.attr, why))
    return out


def _class(path):
    mod, _, name = path.rpartition('.')
    try:
        m = importlib.import_module('dnvlab.' + mod)
    except ImportError:
        m = importlib.import_module(mod)
    return getattr(m, name)


def _self_attrs(cls):
    """The attributes the code of cls (and of its bases) assigns to self."""
    out = set()
    for k in inspect.getmro(cls):
        try:
            src = textwrap.dedent(inspect.getsource(k))
        except (OSError, TypeError):
            continue
        for n in ast.walk(ast.parse(src)):
            if isinstance(n, ast.Attribute) and isinstance(n.value, ast.Name) \
                    and n.value.id == 'self' and isinstance(n.ctx, ast.Store):
                out.add(n.attr)
    return out


def _has(cls, attr, cache):
    if inspect.getattr_static(cls, attr, None) is not None:
        return True
    if dataclasses.is_dataclass(cls) and attr in {f.name for f in dataclasses.fields(cls)}:
        return True
    if hasattr(cls, '_fields') and attr in cls._fields:       # a namedtuple
        return True
    if cls not in cache:
        cache[cls] = _self_attrs(cls)
    return attr in cache[cls]


def method_problems(source, receivers, name='<file>'):
    """[text] of the attribute reads on the receivers of source that name nothing of the
    receiver's class, and of the method calls on them that do not bind."""
    tree = ast.parse(source)
    cache = {}
    out = []
    calls = {id(n.func): n for n in ast.walk(tree)
             if isinstance(n, ast.Call) and isinstance(n.func, ast.Attribute)}
    for n in ast.walk(tree):
        if not (isinstance(n, ast.Attribute) and isinstance(n.ctx, ast.Load)):
            continue
        recv = ast.unparse(n.value)
        if receivers.get(recv) is None:
            continue
        cls = _class(receivers[recv])
        if not _has(cls, n.attr, cache):
            out.append('%s:%d: %s (%s) has no %s' % (name, n.lineno, recv, receivers[recv],
                                                     n.attr))
            continue
        call = calls.get(id(n))
        if call is None:
            continue
        tgt = _callable_target(cls, n.attr)
        why = _bind(tgt[0], call, tgt[1]) if tgt else ''
        if why:
            out.append('%s:%d: %s.%s' % (name, n.lineno, recv, why))
    return out


def read(rel):
    with open(os.path.join(PERF_DIR, rel)) as f:
        return f.read()


class ModuleCalls(unittest.TestCase):

    def test_every_read_and_call_of_a_lab_module_binds(self):
        probs = []
        seen = 0
        for rel in sources():
            src = read(rel)
            probs += module_problems(src, rel)
            seen += 'dnvlab' in src
        self.assertGreaterEqual(seen, 6)
        self.assertEqual(probs, [])

    def test_the_check_finds_a_wrong_call(self):
        src = ('import spdk_proc\n'
               'from spdk_proc import SpdkProc\n'
               'def f(w):\n'
               '    from dnvlab import flows, names\n'
               '    from dnvlab import status as lstatus\n'
               '    from dnvlab import host as lhost\n'
               '    flows.create_pool(w, "p1", legs=2, colour=1)\n'    # no such keyword
               '    flows.no_such_flow(w)\n'                            # no such function
               '    names.KERNEL_HOST_NQN\n'                            # fine
               '    names.NO_SUCH_NQN\n'                                # no such constant
               '    lstatus.pool_sound(w, "p1")\n'                      # fine
               '    lhost.KernelHost.for_world(w, 1, 2, 3)\n'          # too many arguments
               '    spdk_proc.SpdkProc("cn_a", nothing=1)\n'            # no such keyword
               '    SpdkProc("cn_a", cores="0x1")\n'                    # fine
               '    flows.create_pool(*a)\n'                            # not judged
               'def g(names):\n'
               '    names.whatever()\n')                                # not the lab's names
        probs = module_problems(src)
        self.assertEqual(len(probs), 5, probs)
        self.assertTrue(any('no_such_flow' in x for x in probs))
        self.assertTrue(any('NO_SUCH_NQN' in x for x in probs))
        self.assertFalse(any('whatever' in x for x in probs))


class Methods(unittest.TestCase):

    def test_every_method_call_on_a_lab_object_binds(self):
        probs = []
        for rel, receivers in sorted(RECEIVERS.items()):
            probs += method_problems(read(rel), receivers, rel)
        self.assertEqual(probs, [])

    def test_the_table_names_classes_and_files(self):
        have = set(sources())
        for rel, receivers in RECEIVERS.items():
            self.assertIn(rel, have)
            for recv, path in receivers.items():
                if path is not None:
                    self.assertTrue(inspect.isclass(_class(path)), (rel, recv, path))

    def test_the_check_finds_a_wrong_method_call(self):
        src = ('def f(w, kh, r, p):\n'
               '    w.listen("cn_a")\n'                                 # fine
               '    w.listen("cn_a", 2)\n'                              # too many arguments
               '    w.record.pool("p1")\n'                              # fine
               '    w.no_such_method()\n'                               # no such attribute
               '    kh.wait_head("nqn", 1, 60.0, size=1, colour=2)\n'  # no such keyword
               '    p.slices[0]\n'                                      # a dataclass field
               '    p.no_field\n')                                      # no such field
        rec = {'w': _W, 'w.record': _R, 'kh': _KH, 'p': 'model.Pool'}
        probs = method_problems(src, rec)
        self.assertEqual(len(probs), 4, probs)
        self.assertTrue(any('no_such_method' in x for x in probs))
        self.assertTrue(any('no_field' in x for x in probs))


if __name__ == '__main__':
    unittest.main()
