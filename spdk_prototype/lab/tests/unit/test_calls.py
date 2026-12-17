# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""A static check of the calls between the lab's modules: every call module.function(...) in
lab/dnvlab, where module is a sibling module (from . import x [as y]) or a module of the mirror
harness and python/ (common, checker, sbdecode, dnv_rpc, spdk_proc), names a function that
exists and binds to its signature (the number of positional arguments, the keyword names).
Such a call that does not bind is a TypeError (or an AttributeError) only when the line runs,
on the lane: a change to a function of one module that keeps a caller in another written
against the old one shows here first. Calls with *args or **kwargs are not judged.

The calls of methods escape that check: agent._event(...), w.rpc_log(node).since(...), P.gate(...)
are calls on objects, not on modules. For the modules it lists (snapshots.py, stripes.py and
flows_m7.py), RECEIVERS names the class of each object by the name it has there (scoped to one
function where the same name means two classes), and method_problems() checks every attribute
read on those names (a method, a property, a class attribute, a dataclass field or an attribute
the class's own code assigns to self) and every call of a method against its signature. No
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
LAB = os.path.join(os.path.dirname(os.path.abspath(__file__)), '..', '..')
sys.path.insert(0, LAB)

import dnvlab  # noqa: E402,F401  (puts python/ and the mirror harness on sys.path)

PKG = os.path.join(LAB, 'dnvlab')
OUTSIDE = ('common', 'checker', 'sbdecode', 'dnv_rpc', 'spdk_proc')


def module_names():
    return sorted(f[:-3] for f in os.listdir(PKG) if f.endswith('.py') and f != '__init__.py')


def aliases(tree):
    """{name in the module: (module to import, label)} of its sibling and outside imports."""
    out = {}
    for n in ast.walk(tree):
        if isinstance(n, ast.ImportFrom) and n.level == 1 and n.module is None:
            for a in n.names:
                out[a.asname or a.name] = ('dnvlab.' + a.name, a.name)
        elif isinstance(n, ast.Import):
            for a in n.names:
                if a.name in OUTSIDE:
                    out[a.asname or a.name] = (a.name, a.name)
    return out


def call_problems(source, name='<module>'):
    """[text] of the calls module.function(...) in source that name no function of that module
    or do not bind to its signature."""
    tree = ast.parse(source)
    al = aliases(tree)
    out = []
    for n in ast.walk(tree):
        if not (isinstance(n, ast.Call) and isinstance(n.func, ast.Attribute)
                and isinstance(n.func.value, ast.Name) and n.func.value.id in al):
            continue
        mod_name, label = al[n.func.value.id]
        mod = importlib.import_module(mod_name)
        attr = n.func.attr
        if not hasattr(mod, attr):
            out.append('%s:%d: %s has no %s' % (name, n.lineno, label, attr))
            continue
        fn = getattr(mod, attr)
        if not callable(fn):
            continue
        if any(isinstance(a, ast.Starred) for a in n.args) or \
                any(k.arg is None for k in n.keywords):
            continue
        try:
            sig = inspect.signature(fn)
        except (TypeError, ValueError):
            continue
        try:
            sig.bind(*[None] * len(n.args), **{k.arg: None for k in n.keywords})
        except TypeError as e:
            out.append('%s:%d: %s.%s%s: %s' % (name, n.lineno, label, attr, sig, e))
    return out


# {module file: {receiver: class}}: a receiver is a name or a dotted path as the module writes
# it ('agent.store', 'w.rpc_log(B)'), or 'function.receiver' for that function only; a class is
# 'module.Class' of dnvlab (or of the mirror harness)
_AGENT, _STORE, _CLIENT = 'cn.CnAgent', 'node.CnStore', 'rpc.RecordingClient'
RECEIVERS = {
    'snapshots.py': {
        'agent': _AGENT, 'agent.store': _STORE, 'agent.c': _CLIENT, 'c': _CLIENT,
        'client': _CLIENT, 'P': 'cn.Probe', 'rows': 'node.Rows',
        'st': 'snapshots.SnapState', 'state(agent)': 'snapshots.SnapState',
    },
    'stripes.py': {
        'agent': _AGENT, 'agent.c': _CLIENT, 'P': 'cn.Probe', 'rows': 'node.Rows',
    },
    'flows_m7.py': {
        'w': 'world.World', 'r': 'model.Record', 'w.record': 'model.Record', 'c.r': 'model.Record',
        'model.Record': 'model.Record', 'p': 'model.Pool', 'o': 'model.Volume',
        'v': 'model.Volume', 'c': 'flows_m5.Case', 'tc': 'flows_m7.TornCase',
        'self': None,   # several classes: their own attributes are not judged
        'a': _AGENT, 'b': _AGENT, 'self.agent': _AGENT,
        'a.store': _STORE, 'b.store': _STORE, 'w.store(A)': _STORE,
        'cl': _CLIENT, 'vc': _CLIENT, 'c.sh.client': _CLIENT, 'c.sh': 'host.SpdkHost',
        'c.kh': 'host.KernelHost', 'c.kh.klog': 'host.KernelLog',
        'loads.SpdkLoad': 'loads.SpdkLoad', 'loads.KernelLoad': 'loads.KernelLoad',
        'sload': 'loads.SpdkLoad', 'top': 'loads.SpdkLoad', 'fill': 'loads.SpdkLoad',
        'lo_': 'loads.SpdkLoad', 'lv': 'loads.SpdkLoad', 'ld': 'loads.SpdkLoad',
        'self.ld': 'loads.SpdkLoad', 'kload': 'loads.KernelLoad',
        'io': 'flows.HostIo', 'io_o': 'flows_m7.CnIo', 'io_v': 'flows_m7.CnIo',
        'snapshot_diverge.io_o': 'flows.HostIo', 'snapshot_diverge.io_v': 'flows.HostIo',
        'kio': 'flows_m7.CnIo', "ios['o']": 'flows_m7.CnIo', "ios['s1']": 'flows_m7.CnIo',
        "ios['s2']": 'flows_m7.CnIo', "ios['s3']": 'flows_m7.CnIo', 'cio': 'flows_m7.CnIo',
        'w.rpc_log(A)': 'rpc.RpcLog', 'w.rpc_log(B)': 'rpc.RpcLog',
        'w.rpc_log(node)': 'rpc.RpcLog', 'w.rpc_log(pc)': 'rpc.RpcLog',
        'bar': 'flows_m7.Barrier', 'ev': 'flows_m7.Events', 'tc.events': 'flows_m7.Events',
        'tc.c': 'flows_m5.Case', 'nb': _AGENT, 'first': 'node.Rows',
    },
}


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
    if cls not in cache:
        cache[cls] = _self_attrs(cls)
    return attr in cache[cls]


def _scopes(tree):
    """{id(node): the name of the innermost function holding it}."""
    out = {}

    def walk(n, fn):
        for ch in ast.iter_child_nodes(n):
            f = ch.name if isinstance(ch, (ast.FunctionDef, ast.AsyncFunctionDef)) else fn
            out[id(ch)] = f
            walk(ch, f)
    walk(tree, None)
    return out


def method_problems(source, receivers, name='<module>'):
    """[text] of the attribute reads on the receivers of source (RECEIVERS' form) that name
    nothing of the receiver's class, and of the method calls on them that do not bind to the
    method's signature."""
    tree = ast.parse(source)
    scope = _scopes(tree)
    cache = {}
    out = []
    calls = {id(n.func): n for n in ast.walk(tree)
             if isinstance(n, ast.Call) and isinstance(n.func, ast.Attribute)}
    for n in ast.walk(tree):
        if not (isinstance(n, ast.Attribute) and isinstance(n.ctx, ast.Load)):
            continue
        recv = ast.unparse(n.value)
        fn = scope.get(id(n))
        key = '%s.%s' % (fn, recv) if fn and '%s.%s' % (fn, recv) in receivers else recv
        if receivers.get(key) is None:
            continue
        cls = _class(receivers[key])
        attr = n.attr
        if not _has(cls, attr, cache):
            out.append('%s:%d: %s (%s) has no %s' % (name, n.lineno, recv, receivers[key], attr))
            continue
        call = calls.get(id(n))
        if call is None or any(isinstance(a, ast.Starred) for a in call.args) or \
                any(k.arg is None for k in call.keywords):
            continue
        st = inspect.getattr_static(cls, attr, None)
        if isinstance(st, staticmethod):
            f, lead = st.__func__, []
        elif isinstance(st, classmethod):
            f, lead = getattr(cls, attr), []
        elif inspect.isfunction(st):
            f, lead = st, [None]
        else:
            continue            # a property, a class or an attribute set on self: not judged
        try:
            inspect.signature(f).bind(*(lead + [None] * len(call.args)),
                                      **{k.arg: None for k in call.keywords})
        except TypeError as e:
            out.append('%s:%d: %s.%s%s: %s' % (name, n.lineno, recv, attr,
                                               inspect.signature(f), e))
    return out


class Calls(unittest.TestCase):

    def test_every_call_between_modules_binds(self):
        probs = []
        seen = 0
        for m in module_names():
            with open(os.path.join(PKG, m + '.py')) as f:
                src = f.read()
            seen += 1
            probs += call_problems(src, m + '.py')
        self.assertGreater(seen, 20)
        self.assertEqual(probs, [])

    def test_the_check_finds_a_wrong_call(self):
        src = ('from . import failover as fo\n'
               'from . import names\n'
               'import common\n'
               'fo.watch(w, [a], until, 1, 2, bound=3)\n'      # bound twice
               'fo.set_levels(w, p, "x")\n'                     # no such function
               'names.hex16(1, 2, 3)\n'                         # too many arguments
               'common.check(True, "fine")\n'
               'fo.watch(*args)\n')                             # not judged
        probs = call_problems(src)
        self.assertEqual(len(probs), 3, probs)
        self.assertTrue(any('set_levels' in x for x in probs))



class Methods(unittest.TestCase):

    def test_every_method_call_of_the_m7_modules_binds(self):
        probs = []
        for fname, receivers in sorted(RECEIVERS.items()):
            with open(os.path.join(PKG, fname)) as f:
                probs += method_problems(f.read(), receivers, fname)
        self.assertEqual(probs, [])

    def test_the_table_names_classes(self):
        for receivers in RECEIVERS.values():
            for recv, path in receivers.items():
                if path is not None:
                    self.assertTrue(inspect.isclass(_class(path)), (recv, path))

    def test_the_check_finds_a_wrong_method_call(self):
        src = ('def f(agent, w, P):\n'
               '    agent._event(sp, "x", v=1)\n'               # fine
               '    agent._report(sp, "snapshot")\n'            # an argument missing
               '    agent.timeline.append(1)\n'                 # an attribute set in __init__
               '    agent.timelines\n'                          # no such attribute
               '    w.rpc_log(n).since(m, a, b)\n'              # too many arguments
               '    P.lvols(lvs, refresh=True, again=1)\n'      # no such keyword
               'def g(io):\n'
               '    io.verify()\n')                             # a CnIo here: fine
        rec = {'agent': 'cn.CnAgent', 'w.rpc_log(n)': 'rpc.RpcLog', 'P': 'cn.Probe',
               'io': 'flows.HostIo', 'g.io': 'flows_m7.CnIo'}
        probs = method_problems(src, rec)
        self.assertEqual(len(probs), 4, probs)
        self.assertTrue(any('timelines' in x for x in probs))
        self.assertFalse(any('verify' in x for x in probs))


if __name__ == '__main__':
    unittest.main()
