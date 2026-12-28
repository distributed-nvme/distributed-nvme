#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Portability check of dataplane/ (part of `make check`).

The folder must be self-contained and anonymous: it may not name the build host it was made on,
its user, its test VMs, or a path outside itself, but for the few inputs its build reads from dnv's
repository around it (README.md, rule 6; item 5). The check fails, with file and line, on:

1. forbidden strings in any file or file name: the original owner's login name, the libvirt
   subnet and the names of the original test VMs (these three in any letter case), the session
   scratch prefix. In upstream content (the fork
   under blobstore/spdk/, the saved patches and reproducer) a generic home-directory path or a
   private-range address is compared against the allow-list; everywhere else such a string is
   an error unless the allow-list names it;
2. a Markdown link that does not resolve, a token starting with blobstore/, mirror/, docs/ or
   app/dnv_tgt/ that does not resolve, and a spdk-26.09/<path> citation that does not resolve
   when the bootstrap's SPDK tree is present (skipped with a message when it is not). In the
   new documents (README.md, the component READMEs, docs/, the harness and python READMEs)
   every token that starts with a top-level name of the folder must resolve;
3. a symbolic link that leaves the folder or has an absolute target, a nested git repository
   that is not tracked, CR line endings in a text file, file or directory names that differ
   only by case, a file larger than the size limit that is not listed, and under scripts/ a
   file with a #! line but no executable bit;
4. an entry of the git index under the folder that leads out of it: a gitlink (its content
   lives in another repository), or a symbolic link whose target, as git stores it, is
   absolute or leaves the folder (a link the working tree holds as a link is judged by item 3
   instead). The repository's files outside the folder are not checked: the folder lives in
   dnv's repository beside its other files;
5. rule 6's exception kept narrow: an entry of the stage list (scripts/stage-files.txt) with the
   source root (a file of the repository around the folder) whose path check_portable.conf's
   [root-inputs] does not list; and, when the folder lies in dnv's repository (its parent holds
   go.mod; otherwise a note), a listed input that the repository does not hold, or one that
   leaves it.

Which files are upstream content, carried sets and new documents, the size limit, the list
of large files and the repository's inputs are data: check_portable.conf. Allowed exceptions (string or token, file, reason)
are data too: check_portable.allow.

Files checked: in a git repository that tracks the folder (scripts/check_portable.py is in its
index), the tracked files under the folder plus the untracked files that are not ignored (so the
check is useful before a commit); otherwise every file under the folder except what .gitignore's
patterns exclude, and item 4 is skipped with a note. When git fails for any reason other than
"not a git repository" (dubious ownership, a stray GIT_DIR, git missing next to a .git), the
check stops with status 2 and git's message. Python standard library only.

Usage:
    check_portable.py [--root DIR] [--verbose]
    check_portable.py --self-test
Exit status: 0 no finding, 1 findings, 2 usage or internal error (the folder was not checked).
"""

import argparse
import configparser
import fnmatch
import glob
import os
import re
import stat
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
DEFAULT_ROOT = os.path.dirname(HERE)
CONF_NAME = 'check_portable.conf'
ALLOW_NAME = 'check_portable.allow'
# Files every listing of the folder must contain; without them the listing went wrong.
ANCHORS = ('README.md', 'scripts/check_portable.py')
# Item 5: the stage list, its source for the repository around the folder, and the file of the
# repository's root that marks it as dnv's (a Go module).
STAGE_LIST = 'scripts/stage-files.txt'
ROOT_SOURCE = 'root'
REPO_MARK = 'go.mod'

# Item 1: the forbidden strings, built from pieces so that this file does not match itself.
# The subnet is matched as a prefix (192.168.<net>.x, .$i, .{10,11}, "the ... subnet"), also
# with the dots escaped once or twice as in a regular expression.
FORBIDDEN = [
    ('login name of the original build host', re.compile('yu' + 'peng', re.IGNORECASE)),
    ('the original test VMs\' subnet',
     re.compile(r'(?<![0-9])192\\{0,2}\.168\\{0,2}\.' + '122' + r'(?![0-9])')),
    ('name of an original test VM', re.compile('ubuntu' + '2604', re.IGNORECASE)),
    ('session scratch path', re.compile('/tmp/' + 'claude')),
]
HOME_RX = re.compile('/' + 'home' + r'/[A-Za-z0-9_.\-]*')
PRIVATE_RX = re.compile(r'(?<![0-9.])(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}'
                        r'|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3}'
                        r'|192\.168\.\d{1,3}\.\d{1,3})(?![0-9])')

# Item 2: tokens. A token starts at a boundary (not inside a word, a path or a URL; also right
# after an escaped \n or \t or a quote, as in JSON text) and is made of path characters.
BOUNDARY = r'(?:(?<=\\[nt"])|(?<![A-Za-z0-9_.\-/~$<>@:\\]))'
PATHCHARS = r'(?:[A-Za-z0-9_.\-+*/]|<[A-Za-z][A-Za-z0-9_-]*>|\{[^{}\s"\\`]*\})*'
GENERAL_PREFIXES = ('blobstore/', 'mirror/', 'docs/', 'app/dnv_tgt/')
CITE_PREFIX = 'spdk-26.09/'
LINK_RX = re.compile(r'\]\(\s*(<[^>\n]*>|[^()\s]+)(?:\s+"[^"\n]*")?\s*\)')
SCHEME_RX = re.compile(r'^[A-Za-z][A-Za-z0-9+.\-]*:')


class Finding:
    def __init__(self, path, line, item, msg, subject=None):
        self.path, self.line, self.item, self.msg, self.subject = path, line, item, msg, subject

    def __str__(self):
        loc = '%s:%d' % (self.path, self.line) if self.line else self.path
        return '%s: [%s] %s' % (loc, self.item, self.msg)


class Fatal(Exception):
    """The folder could not be checked (exit status 2)."""


# ---------------------------------------------------------------------------------------------
# configuration and allow-list

class Config:
    def __init__(self, root, conf_path=None, allow_path=None):
        self.root = root
        conf_path = conf_path or os.path.join(root, 'scripts', CONF_NAME)
        allow_path = allow_path or os.path.join(root, 'scripts', ALLOW_NAME)
        cp = configparser.ConfigParser(allow_no_value=True, delimiters=('=',),
                                       comment_prefixes=('#',), inline_comment_prefixes=None,
                                       interpolation=None)
        cp.optionxform = str
        if not cp.read(conf_path, encoding='utf-8'):
            raise Fatal('cannot read %s' % conf_path)
        sec = lambda name: [k for k in cp[name]] if cp.has_section(name) else []
        self.upstream = sec('upstream')
        self.carried = sec('carried')
        self.new_docs = sec('new-docs')
        self.tools = sec('tools')
        self.large_files = sec('large-files')
        self.root_inputs = sec('root-inputs')
        self.max_size = int(cp.get('settings', 'max_size', fallback=str(2 * 1024 * 1024)))
        self.allow = []
        if os.path.exists(allow_path):
            for ln, line in enumerate(open(allow_path, encoding='utf-8'), 1):
                line = line.rstrip('\n')
                if not line.strip() or line.lstrip().startswith('#'):
                    continue
                f = line.split('\t')
                if len(f) != 3 or not all(x.strip() for x in f):
                    raise Fatal('%s:%d: want "string<TAB>file<TAB>reason"' % (allow_path, ln))
                self.allow.append((f[0], f[1], f[2]))
        self.allow_used = set()

    @staticmethod
    def match(rel, globs):
        return any(fnmatch.fnmatchcase(rel, g) for g in globs)

    def allowed(self, subject, rel):
        for i, (s, g, _) in enumerate(self.allow):
            if s == subject and fnmatch.fnmatchcase(rel, g):
                self.allow_used.add(i)
                return True
        return False


# ---------------------------------------------------------------------------------------------
# the files to check

def git_run(args, cwd):
    """Run git (messages in English); the CompletedProcess, or None if git cannot be started."""
    try:
        return subprocess.run(['git'] + args, cwd=cwd, capture_output=True,
                              env=dict(os.environ, LC_ALL='C'))
    except OSError:
        return None


def git(args, cwd):
    """git's standard output; Fatal with git's message when it fails."""
    r = git_run(args, cwd)
    if r is None:
        raise Fatal('cannot run git %s' % ' '.join(args))
    if r.returncode != 0:
        raise Fatal('git %s failed: %s' % (' '.join(args),
                                           r.stderr.decode('utf-8', 'replace').strip()))
    return r.stdout


def dot_git_above(root):
    """Is there a .git in root or a parent (below GIT_CEILING_DIRECTORIES)?"""
    ceil = [os.path.realpath(c) for c in
            os.environ.get('GIT_CEILING_DIRECTORIES', '').split(os.pathsep) if c]
    d = os.path.realpath(root)
    while True:
        if os.path.lexists(os.path.join(d, '.git')):
            return True
        up = os.path.dirname(d)
        if up == d or up in ceil:
            return False
        d = up


def repo_top(root):
    """The top of the git work tree around root; None when there is none. Any other git failure
    is Fatal: the tracked files cannot be known, and walking instead would skip item 4."""
    r = git_run(['rev-parse', '--is-inside-work-tree'], root)
    if r is None:
        if dot_git_above(root):
            raise Fatal('git cannot be started, but there is a .git in this folder or above it: '
                        'install git to check the tracked files')
        return None
    if r.returncode != 0:
        err = r.stderr.decode('utf-8', 'replace').strip()
        if 'not a git repository' in err and 'GIT_DIR' not in os.environ:
            return None
        raise Fatal('git rev-parse failed: %s' % err)
    # only when the folder itself is part of that repository's work tree
    if r.stdout.decode().strip() != 'true':
        return None
    return git(['rev-parse', '--show-toplevel'], root).decode().strip()


def gitignore_patterns(root):
    pats = []
    p = os.path.join(root, '.gitignore')
    if os.path.exists(p):
        for line in open(p, encoding='utf-8'):
            line = line.strip()
            if line and not line.startswith('#') and not line.startswith('!'):
                pats.append(line)
    return pats


def ignored(rel, is_dir, pats):
    name = os.path.basename(rel)
    for p in pats:
        dir_only = p.endswith('/')
        q = p.rstrip('/')
        if dir_only and not is_dir:
            continue
        if q.startswith('/'):
            if fnmatch.fnmatchcase(rel, q[1:]):
                return True
        elif '/' in q:
            if fnmatch.fnmatchcase(rel, q):
                return True
        elif fnmatch.fnmatchcase(name, q):
            return True
    return False


def list_files(root):
    """Return (files, modes, top, why): files SP-relative (a nested repository as 'dir/'); modes
    from the git index where tracked; top None and why the reason when the folder was walked."""
    top = repo_top(root)
    modes = {}
    why = 'not inside a git repository: walked the folder; item 4 skipped'
    if top is not None and not git(['ls-files', '-z', '--', ANCHORS[1]], root):
        # a repository around the folder that ignores it or does not track it: its lists
        # would be empty or someone else's files
        top = None
        why = ('the git repository around this folder does not track it (no %s in its '
               'index): walked the folder; item 4 skipped' % ANCHORS[1])
    if top is not None:
        tracked = git(['ls-files', '-s', '-z', '--', '.'], root)
        others = git(['ls-files', '--others', '--exclude-standard', '-z', '--', '.'], root)
        files = []
        for ent in tracked.decode('utf-8', 'surrogateescape').split('\0'):
            if not ent:
                continue
            meta, path = ent.split('\t', 1)
            mode = meta.split()[0]
            modes[path] = mode
            if path not in files:
                files.append(path)
        for path in others.decode('utf-8', 'surrogateescape').split('\0'):
            if path and path not in modes:
                files.append(path)       # an untracked nested repository comes as 'dir/'
        return sorted(set(files)), modes, top, None
    pats = gitignore_patterns(root)
    files = []
    for dirpath, dirs, fs in os.walk(root):
        reld = os.path.relpath(dirpath, root)
        reld = '' if reld == '.' else reld
        keep = []
        for d in sorted(dirs):
            r = os.path.join(reld, d) if reld else d
            link = os.path.islink(os.path.join(dirpath, d))
            # as in git, a pattern ending in '/' matches real directories only, not links
            if d == '.git' or ignored(r, not link, pats):
                continue
            if link:
                files.append(r)          # a symbolic link to a folder: checked as a link
                continue
            if os.path.lexists(os.path.join(dirpath, d, '.git')):
                files.append(r + '/')    # a nested repository, as git lists it; walked too
            keep.append(d)
        dirs[:] = keep
        for f in sorted(fs):
            r = os.path.join(reld, f) if reld else f
            if f != '.git' and not ignored(r, False, pats):
                files.append(r)
    return sorted(files), modes, None, why


def text_attr_exempt(root):
    """Globs that .gitattributes marks -text (their bytes are kept as they are)."""
    out = []
    p = os.path.join(root, '.gitattributes')
    if os.path.exists(p):
        for line in open(p, encoding='utf-8'):
            f = line.split()
            if len(f) >= 2 and '-text' in f[1:]:
                out.append(f[0])
    return out


# ---------------------------------------------------------------------------------------------
# helpers for item 2

def expand_braces(p):
    m = re.search(r'\{([^{}]*)\}', p)
    if not m:
        return [p]
    res = []
    for alt in m.group(1).split(','):
        res.extend(expand_braces(p[:m.start()] + alt + p[m.end():]))
    return res


def resolves(base, path):
    """Does base/path exist, inside base? Globs, {a,b} and placeholders such as <name> are
    allowed; a glob or placeholder needs one match, every alternative of {a,b} must resolve."""
    path = re.sub(r'<[A-Za-z][A-Za-z0-9_-]*>', '*', path)
    for q in expand_braces(path):
        full = os.path.join(base, q)
        r = os.path.relpath(os.path.normpath(full), base)
        if r == '..' or r.startswith('..' + os.sep):
            return False                 # leaves the folder through '..'
        if any(ch in q for ch in '*?['):
            if not glob.glob(os.path.join(glob.escape(base), q)):
                return False
        elif not os.path.lexists(full):
            return False
    return True


def strip_code_spans(line):
    return re.sub(r'`[^`]*`', lambda m: ' ' * len(m.group(0)), line)


def line_of(text, pos):
    return text.count('\n', 0, pos) + 1


# ---------------------------------------------------------------------------------------------
# the checks

class Checker:
    def __init__(self, root, cfg, verbose=False):
        self.root = os.path.abspath(root)
        self.cfg = cfg
        self.verbose = verbose
        self.findings = []
        self.notes = []
        self.spdk = os.path.join(self.root, 'spdk-26.09')
        self.have_spdk = os.path.isdir(os.path.join(self.spdk, 'include', 'spdk'))
        self.counts = {'links': 0, 'tokens': 0, 'citations': 0}

    def add(self, *a, **k):
        self.findings.append(Finding(*a, **k))

    def run(self):
        files, modes, top, why = list_files(self.root)
        self.files = files
        missing = [a for a in ANCHORS if a not in files]
        if missing:
            raise Fatal('the list of files to check (%d files) lacks %s: wrong --root, or the '
                        'listing went wrong' % (len(files), ' and '.join(missing)))
        self.top_names = sorted({f.split('/', 1)[0] for f in files})
        exempt_cr = text_attr_exempt(self.root)
        if not self.have_spdk:
            self.notes.append('spdk-26.09/ is not present here: spdk-26.09/<path> citations '
                              'were not checked (run scripts/bootstrap.sh first)')
        if top is None:
            self.notes.append(why)
        for rel in files:
            full = os.path.join(self.root, rel)
            for what, rx in FORBIDDEN:
                if rx.search(rel):
                    self.add(rel, 0, '1', 'forbidden string (%s) in the file name' % what)
            if modes.get(rel) == '160000':
                continue                 # a gitlink: item 4
            if rel.endswith('/'):
                self.add(rel.rstrip('/'), 0, '3', 'nested git repository: would be committed '
                         'as a submodule pointer')
                continue
            if os.path.islink(full):
                self.check_link(rel, full)
                continue
            if not os.path.exists(full):
                self.notes.append('%s: tracked but missing in the working tree, skipped' % rel)
                continue
            if os.path.isdir(full):
                self.notes.append('%s: a directory where git lists a file, skipped' % rel)
                continue
            if not stat.S_ISREG(os.stat(full).st_mode):
                self.notes.append('%s: not a regular file (FIFO, socket or device), skipped'
                                  % rel)
                continue
            with open(full, 'rb') as fh:
                data = fh.read()
            self.check_size(rel, len(data))
            self.check_forbidden(rel, data)
            binary = b'\0' in data
            if binary:
                continue
            if b'\r' in data and not self.cfg.match(rel, exempt_cr):
                self.add(rel, data.count(b'\n', 0, data.index(b'\r')) + 1, '3',
                         'CR line ending in a text file')
            if rel.startswith('scripts/') and data.startswith(b'#!'):
                mode = modes.get(rel)
                exe = (mode == '100755') if mode else bool(os.stat(full).st_mode & stat.S_IXUSR)
                if not exe:
                    self.add(rel, 1, '3', 'has a #! line but no executable bit')
            if self.cfg.match(rel, self.cfg.upstream) or self.cfg.match(rel, self.cfg.tools):
                continue
            text = data.decode('utf-8', 'replace')
            self.check_tokens(rel, text)
            if rel.endswith('.md'):
                self.check_md_links(rel, text)
        self.check_case(files)
        if top is not None:
            self.check_index_links()
        self.check_root_inputs()
        return self.findings

    # item 1
    def check_forbidden(self, rel, data):
        text = data.decode('utf-8', 'replace')
        for what, rx in FORBIDDEN:
            for m in rx.finditer(text):
                self.add(rel, line_of(text, m.start()), '1', 'forbidden string (%s)' % what)
        if self.cfg.match(rel, self.cfg.tools):
            return                                # the allow-list names such strings on purpose
        upstream = self.cfg.match(rel, self.cfg.upstream)
        for rx, what in ((HOME_RX, 'home-directory path'), (PRIVATE_RX, 'private-range address')):
            for m in rx.finditer(text):
                s = m.group(0)
                if any(f.search(s) for _, f in FORBIDDEN):
                    continue                      # already reported above
                if self.cfg.allowed(s, rel):
                    continue
                if upstream:
                    self.add(rel, line_of(text, m.start()), '1',
                             'upstream content: %s %r is not in the allow-list (review it, then '
                             'list it with a reason)' % (what, s), subject=s)
                else:
                    self.add(rel, line_of(text, m.start()), '1', '%s %r' % (what, s), subject=s)

    # item 2
    def check_tokens(self, rel, text):
        # carried sets never get the strict rule (their mk/, scripts/, python/, lib/, module/,
        # test/, include/ tokens mostly mean SPDK's tree)
        strict = self.cfg.match(rel, self.cfg.new_docs) and not self.cfg.match(rel, self.cfg.carried)
        names = [n for n in self.top_names if os.path.isdir(os.path.join(self.root, n))]
        prefixes = list(GENERAL_PREFIXES)
        if strict:
            prefixes += [n + '/' for n in names]
        alt = '|'.join(re.escape(p) for p in sorted(set(prefixes + [CITE_PREFIX]), key=len,
                                                     reverse=True))
        rx = re.compile(BOUNDARY + '(?:' + alt + ')' + PATHCHARS)
        for m in rx.finditer(text):
            tok = m.group(0).rstrip('.')
            if tok.startswith(CITE_PREFIX):
                if not self.have_spdk:
                    continue
                self.counts['citations'] += 1
                path = tok[len(CITE_PREFIX):]
                if path and not resolves(self.spdk, path) and not self.cfg.allowed(tok, rel):
                    self.add(rel, line_of(text, m.start()), '2',
                             'citation %s does not resolve in spdk-26.09/' % tok, subject=tok)
                continue
            self.counts['tokens'] += 1
            if not resolves(self.root, tok) and not self.cfg.allowed(tok, rel):
                self.add(rel, line_of(text, m.start()), '2', 'path %s does not resolve' % tok,
                         subject=tok)

    def check_md_links(self, rel, text):
        fence = False
        d = os.path.dirname(os.path.join(self.root, rel))
        for ln, line in enumerate(text.split('\n'), 1):
            if line.lstrip().startswith('```') or line.lstrip().startswith('~~~'):
                fence = not fence
                continue
            if fence:
                continue
            for m in LINK_RX.finditer(strip_code_spans(line)):
                target = m.group(1)
                if target.startswith('<') and target.endswith('>'):
                    target = target[1:-1]
                if not target or target.startswith('#') or SCHEME_RX.match(target):
                    continue
                path = target.split('#', 1)[0].split('?', 1)[0]
                if not path:
                    continue
                self.counts['links'] += 1
                if self.cfg.allowed(target, rel):
                    continue
                if path.startswith('/'):
                    self.add(rel, ln, '2', 'link %s is an absolute path' % target, subject=target)
                    continue
                full = os.path.normpath(os.path.join(d, path))
                if os.path.relpath(full, self.root).startswith('..'):
                    self.add(rel, ln, '2', 'link %s leaves the folder' % target, subject=target)
                elif not os.path.lexists(full):
                    self.add(rel, ln, '2', 'link %s does not resolve' % target, subject=target)

    # item 3
    def check_link(self, rel, full):
        # judged by the target text, which git stores, not by where it leads on this machine
        t = os.readlink(full)
        self.check_forbidden(rel, os.fsencode(t))
        if os.path.isabs(t):
            self.add(rel, 0, '3', 'symbolic link with an absolute target (-> %s)' % t)
            return
        lex = os.path.normpath(os.path.join(os.path.dirname(rel), t))
        if lex == '..' or lex.startswith('..' + os.sep):
            self.add(rel, 0, '3', 'symbolic link leaves the folder (-> %s)' % t)

    def check_size(self, rel, size):
        if size > self.cfg.max_size and not self.cfg.match(rel, self.cfg.large_files):
            self.add(rel, 0, '3', 'file is %d bytes, above the limit of %d, and not listed in '
                     '[large-files]' % (size, self.cfg.max_size))

    def check_case(self, files):
        # every prefix: docs/Foo/a.md and docs/foo/b.md clash in their directory names
        seen = {}
        done = set()
        for f in files:
            parts = f.rstrip('/').split('/')
            for i in range(1, len(parts) + 1):
                p = '/'.join(parts[:i])
                k = p.lower()
                if k not in seen:
                    seen[k] = p
                elif seen[k] != p and p not in done:
                    done.add(p)
                    self.add(p, 0, '3', 'differs only by case from %s' % seen[k])

    # item 4
    def check_index_links(self):
        """Gitlinks and symbolic links in the index under the folder, judged as git stores them."""
        out = git(['ls-files', '-s', '-z', '--', '.'], self.root)
        for ent in out.decode('utf-8', 'surrogateescape').split('\0'):
            if not ent:
                continue
            meta, rel = ent.split('\t', 1)
            mode, sha = meta.split()[:2]
            if mode == '160000':
                self.add(rel, 0, '4', 'gitlink: its content lives in another repository (a '
                         'submodule pointer)')
            elif mode == '120000' and not os.path.islink(os.path.join(self.root, rel)):
                t = git(['cat-file', 'blob', sha], self.root).decode('utf-8', 'surrogateescape')
                lex = os.path.normpath(os.path.join(os.path.dirname(rel), t))
                if os.path.isabs(t) or lex == '..' or lex.startswith('..' + os.sep):
                    self.add(rel, 0, '4', 'symbolic link in the git index leaves the folder '
                             '(-> %s)' % t)


    # item 5
    def check_root_inputs(self):
        """The stage list's source root names only listed inputs; the listed inputs exist in the
        repository around the folder (when it lies in one) and stay inside it."""
        listed = self.cfg.root_inputs
        conf_rel = 'scripts/' + CONF_NAME
        lst = os.path.join(self.root, STAGE_LIST)
        if os.path.isfile(lst):
            with open(lst, encoding='utf-8', errors='replace') as fh:
                for ln, line in enumerate(fh, 1):
                    f = line.split('#', 1)[0].split()
                    if len(f) < 3 or f[1] != ROOT_SOURCE:
                        continue
                    p = f[2]
                    if not any(p == x or (x.endswith('/') and p.startswith(x)) for x in listed):
                        self.add(STAGE_LIST, ln, '5', 'source %s names %s, which [root-inputs] of '
                                 '%s does not list (README.md, rule 6)'
                                 % (ROOT_SOURCE, p, conf_rel), subject=p)
        repo = os.path.dirname(self.root)
        for x in listed:
            lex = os.path.normpath(x)
            if os.path.isabs(x) or lex == '..' or lex.startswith('..' + os.sep):
                self.add(conf_rel, 0, '5', '[root-inputs] lists %s, which leaves the repository'
                         % x, subject=x)
        if not os.path.isfile(os.path.join(repo, REPO_MARK)):
            if listed:
                self.notes.append('the folder\'s parent holds no %s (the folder does not lie in '
                                  'dnv\'s repository): the [root-inputs] were not looked for there'
                                  % REPO_MARK)
            return
        for x in listed:
            full = os.path.join(repo, x)
            if not (os.path.isdir(full) if x.endswith('/') else os.path.isfile(full)):
                self.add(conf_rel, 0, '5', '[root-inputs] lists %s, which the repository around '
                         'the folder does not hold' % x, subject=x)


# ---------------------------------------------------------------------------------------------

def report(checker, cfg, verbose):
    for n in checker.notes:
        print('check_portable: note: %s' % n)
    for f in checker.findings:
        print(f)
    if verbose:
        for i, (s, g, why) in enumerate(cfg.allow):
            print('check_portable: allow-list %s %s: %s (%s)'
                  % ('used' if i in cfg.allow_used else 'UNUSED', g, s, why))
    unused = [cfg.allow[i] for i in range(len(cfg.allow)) if i not in cfg.allow_used]
    for s, g, why in unused:
        print('check_portable: note: allow-list entry not needed any more: %s\t%s' % (s, g))
    print('check_portable: %d files; %d Markdown links, %d path tokens, %d spdk-26.09 citations '
          'checked; %d findings' % (len(checker.files), checker.counts['links'],
                                    checker.counts['tokens'], checker.counts['citations'],
                                    len(checker.findings)))
    return 1 if checker.findings else 0


def self_test():
    """Build small folders in a temporary directory and check that every kind of finding is
    detected, that a clean folder passes, and that this file holds no forbidden string. The
    folders are checked once by walking (GIT_CEILING_DIRECTORIES keeps out a git work tree
    around the temporary directory, so TMPDIR may point into one) and once in scratch git
    repositories (tracked and untracked files, the index modes, item 4: gitlinks and links)."""
    ok = True

    def expect(cond, what):
        nonlocal ok
        print('check_portable: self-test %s: %s' % ('ok  ' if cond else 'FAIL', what))
        ok = ok and cond

    own = open(os.path.abspath(__file__), encoding='utf-8').read()
    expect(not any(rx.search(own) for _, rx in FORBIDDEN), 'this script holds no forbidden string')
    for name in (CONF_NAME, ALLOW_NAME):
        p = os.path.join(HERE, name)
        if os.path.exists(p):
            t = open(p, encoding='utf-8').read()
            expect(not any(rx.search(t) for _, rx in FORBIDDEN), '%s holds no forbidden string' % name)

    login, net, vm = 'yu' + 'peng', '192.168.' + '122', 'ubuntu' + '2604'
    conf = ('[upstream]\nblobstore/spdk/*\n[carried]\ndocs/old/*\n[new-docs]\nREADME.md\n'
            '[tools]\nscripts/check_portable.*\n[large-files]\ndocs/big-listed.bin\n'
            '[root-inputs]\n' + REPO_MARK + '\ndeploy/x.json\ncmd/x/\n'
            '[settings]\nmax_size = 1000\n')
    # the dirty folder's: an input the repository does not hold, and one that leaves it
    conf_bad = conf.replace('[root-inputs]\n', '[root-inputs]\npb/missing.proto\n../up.txt\n')
    stage_list = ('# the stage list\ndnv  repo  scripts/  dnv/scripts/\n'
                  'dnv  %s  deploy/x.json  # a listed input\n'
                  'dnv  %s  cmd/x/main.go  bin/x  # inside a listed directory\n'
                  % (ROOT_SOURCE, ROOT_SOURCE))
    allow = ('/' + 'home/user\tblobstore/spdk/doc/*.md\tSPDK example\n'
             '10.0.' + '0.1\tblobstore/spdk/doc/u.md\tSPDK example\n')

    def w(root, p, s, mode='w'):
        os.makedirs(os.path.dirname(os.path.join(root, p)), exist_ok=True)
        with open(os.path.join(root, p), mode, encoding='utf-8', newline='') as fh:
            fh.write(s)

    def build(root, bad):
        os.makedirs(os.path.join(root, 'scripts'))
        os.makedirs(os.path.join(root, 'docs', 'old'))
        os.makedirs(os.path.join(root, 'mirror', 'module'))
        os.makedirs(os.path.join(root, 'blobstore', 'spdk', 'doc'))
        w(root, 'scripts/' + CONF_NAME, conf_bad if bad else conf)
        # the repository around the folder, with the listed inputs (item 5)
        w(os.path.dirname(root), REPO_MARK, 'module x\n')
        w(os.path.dirname(root), 'deploy/x.json', '{}\n')
        w(os.path.dirname(root), 'cmd/x/main.go', 'package main\n')
        w(root, STAGE_LIST, stage_list + ('dnv  %s  deploy/other.json\n' % ROOT_SOURCE
                                          if bad else ''))
        # the allow-list of the dirty folder tries to admit the login name: it must not
        w(root, 'scripts/' + ALLOW_NAME,
          allow + (login + '\tdocs/old/b.md\ttries to admit a forbidden string\n' if bad else ''))
        w(root, 'scripts/check_portable.py', '# stand-in for the check in the self-test\n')
        w(root, '.gitignore', '/spdk-26.09/\n')
        w(root, 'spdk-26.09/include/spdk/x.h', 'int x;\n')
        w(root, 'mirror/module/x.c', 'int x;\n')
        w(root, 'mirror/module/y.c', 'int y;\n')
        w(root, 'README.md', '# R\nSee [x](mirror/module/x.c) and mirror/module/x.c, '
          'scripts/' + CONF_NAME + ', spdk-26.09/include/spdk/x.h, mirror/module/{x,y}.c and '
          'mirror/module/*.c.\n')
        w(root, 'docs/old/a.md', 'An old note: module/whatever.c stays (carried sets).\n')
        w(root, 'blobstore/spdk/doc/u.md', 'example: /' + 'home/user/spdk and 10.0.' + '0.1\n')
        w(root, 'docs/big-listed.bin', 'x' * 2000)
        w(root, 'scripts/ok.sh', '#!/bin/sh\ntrue\n')
        os.chmod(os.path.join(root, 'scripts/ok.sh'), 0o755)
        if not bad:
            return
        w(root, 'docs/old/b.md', 'login ' + login + ' here\n')
        w(root, 'docs/old/c.md', 'vm ' + net + '.5\n')
        w(root, 'docs/old/d.md', 'name ' + vm + '-x\n')
        w(root, 'docs/old/e.md', 'scratch ' + '/tmp/' + 'claude-1/x\n')
        w(root, 'docs/old/f.md', 'home /' + 'home/someone/x\n')
        w(root, 'docs/old/g.md', '[broken](nope.md) and [out](../../../etc/passwd)\n')
        w(root, 'docs/old/h.md', 'see docs/nope.md\n')
        w(root, 'README.md', '# R\nrun scripts/nope.sh\n', 'a')
        w(root, 'docs/old/cr.txt', 'a\r\nb\r\n')
        w(root, 'scripts/noexec.sh', '#!/bin/sh\ntrue\n')
        os.chmod(os.path.join(root, 'scripts/noexec.sh'), 0o644)
        w(root, 'docs/big.bin', 'x' * 2000)
        w(root, 'blobstore/spdk/doc/v.md', 'example: /' + 'home/other/x and 192.168.' + '1.1\n')
        w(root, 'docs/old/p.md', 'address 10.1.' + '2.3\n')
        os.symlink('/', os.path.join(root, 'docs', 'escape'))
        w(root, 'docs/Case.md', 'x\n')
        w(root, 'docs/case.md', 'x\n')
        w(root, 'docs/old/b2.md', 'Owner: ' + login.title() + '\n')
        w(root, 'docs/old/d2.md', 'host ' + vm.upper() + '-d-01\n')
        w(root, 'docs/old/c2.md', 'the ' + net + ' subnet\n')
        w(root, 'docs/old/c3.md', 'for i in 10 11; do ssh ' + net + '.$i; done\n')
        w(root, 'docs/old/c4.md', 'RX = r"192\\.168\\.' + '122' + '\\.\\d+"\n')
        w(root, 'docs/old/' + login + '-notes.txt', 'clean\n')
        w(root, 'docs/' + vm + '-d-01/run.txt', 'clean\n')
        w(root, 'docs/Foo/a.md', 'x\n')
        w(root, 'docs/foo/b.md', 'x\n')
        os.symlink(os.path.join(root, 'README.md'), os.path.join(root, 'docs', 'abs_in'))
        os.symlink('../../' + os.path.basename(root) + '/README.md',
                   os.path.join(root, 'docs', 'back_in'))
        os.symlink('old/' + login + '.md', os.path.join(root, 'docs', 'login_link'))
        w(root, 'docs/old/g2.md', 'see [abs](/etc/hostname)\n')
        w(root, 'docs/old/h2.md', 'see mirror/module/{x,nope}.c\n')
        w(os.path.dirname(root), 'outside.txt', 'next to the folder\n')
        w(root, 'docs/old/h3.md', 'see docs/../../outside.txt\n')
        w(root, 'docs/old/k.md', 'see spdk-26.09/include/spdk/nope.h\n')
        w(root, 'docs/old/cr2.txt', 'ééé\n' * 3 + 'line4\r\n')
        w(root, 'mirror/vendored/v.txt', 'x\n')
        os.makedirs(os.path.join(root, 'mirror', 'vendored', '.git'))

    def check(root):
        c = Checker(root, Config(root))
        c.run()
        return c, [str(f) for f in c.findings]

    def fatal(fn):
        try:
            fn()
        except Fatal as e:
            print('check_portable: self-test: (expected) error: %s' % e)
            return True
        return False

    old_ceiling = os.environ.get('GIT_CEILING_DIRECTORIES')
    with tempfile.TemporaryDirectory() as tmp0:
        tmp0 = os.path.realpath(tmp0)
        os.environ['GIT_CEILING_DIRECTORIES'] = tmp0 + (os.pathsep + old_ceiling
                                                        if old_ceiling else '')
        try:
            # glob characters and a space in the folder's path must not matter
            tmp = os.path.join(tmp0, 'b [x]')
            clean = os.path.join(tmp, 'clean')
            build(clean, False)
            c, found = check(clean)
            for f in found:
                print('check_portable: self-test (clean) unexpected: %s' % f)
            expect(not found, 'a clean folder passes')
            expect(any('not inside a git repository' in n for n in c.notes),
                   'without a repository the folder is walked')

            dirty = os.path.join(tmp, 'dirty')
            build(dirty, True)
            c, found = check(dirty)
            want = [
                ('docs/old/b.md:1: [1]', 'login name'),
                ('docs/old/c.md:1: [1]', 'VM subnet'),
                ('docs/old/d.md:1: [1]', 'VM name'),
                ('docs/old/e.md:1: [1]', 'scratch path'),
                ('docs/old/f.md:1: [1] home', 'home-directory path outside upstream content'),
                ('docs/old/p.md:1: [1] private', 'private address outside upstream content'),
                ('blobstore/spdk/doc/v.md:1: [1] upstream content: home',
                 'unlisted home path in upstream content'),
                ('blobstore/spdk/doc/v.md:1: [1] upstream content: private',
                 'unlisted private address in upstream content'),
                ('docs/old/g.md:1: [2] link nope.md', 'broken Markdown link'),
                ('docs/old/g.md:1: [2] link ../../../etc/passwd leaves',
                 'link that leaves the folder'),
                ('docs/old/h.md:1: [2] path docs/nope.md', 'token that does not resolve'),
                ('README.md:4: [2] path scripts/nope.sh', 'strict token rule in a new document'),
                ('docs/old/cr.txt:1: [3]', 'CR line ending'),
                ('scripts/noexec.sh:1: [3]', '#! without executable bit'),
                ('docs/big.bin: [3]', 'large file not listed'),
                ('docs/escape: [3]', 'symbolic link leaving the folder'),
                ('docs/old/b2.md:1: [1]', 'login name in another letter case'),
                ('docs/old/d2.md:1: [1]', 'VM name in another letter case'),
                ('docs/old/c2.md:1: [1]', 'VM subnet without a host part'),
                ('docs/old/c3.md:1: [1]', 'VM subnet with a variable host part'),
                ('docs/old/c4.md:1: [1]', 'VM subnet as an escaped regular expression'),
                ('docs/old/%s-notes.txt: [1]' % login, 'login name in a file name'),
                ('docs/%s-d-01/run.txt: [1]' % vm, 'VM name in a directory name'),
                ('docs/abs_in: [3] symbolic link with an absolute target',
                 'symbolic link with an absolute target into the folder'),
                ('docs/back_in: [3] symbolic link leaves',
                 'symbolic link that climbs out and back in'),
                ('docs/login_link:1: [1]', 'login name in a symbolic link target (its text)'),
                ('docs/old/g2.md:1: [2] link /etc/hostname is an absolute path',
                 'Markdown link to an absolute path'),
                ('docs/old/h2.md:1: [2] path mirror/module/{x,nope}.c',
                 'a {a,b} list with one missing alternative'),
                ('docs/old/h3.md:1: [2] path docs/../../outside.txt',
                 'token that leaves the folder through ..'),
                ('docs/old/k.md:1: [2] citation spdk-26.09/include/spdk/nope.h',
                 'spdk-26.09 citation that does not resolve'),
                ('docs/old/cr2.txt:4: [3]', 'CR line ending: line number after UTF-8 text'),
                ('mirror/vendored: [3] nested git repository', 'nested repository (walked)'),
                ('%s:5: [5] source %s names deploy/other.json' % (STAGE_LIST, ROOT_SOURCE),
                 'a stage-list entry of the repository that [root-inputs] does not list'),
                ('scripts/%s: [5] [root-inputs] lists pb/missing.proto, which the repository'
                 % CONF_NAME, 'a listed repository input that the repository does not hold'),
                ('scripts/%s: [5] [root-inputs] lists ../up.txt, which leaves' % CONF_NAME,
                 'a listed repository input that leaves the repository'),
            ]
            if {'Case.md', 'case.md'} <= set(os.listdir(os.path.join(dirty, 'docs'))):
                want.append(('docs/case.md: [3]', 'names differing only by case'))
                want.append(('docs/foo: [3]', 'directory names differing only by case'))
            else:
                print('check_portable: self-test: this file system ignores case; case test skipped')
            for prefix, what in want:
                expect(any(f.startswith(prefix) for f in found), 'detects: ' + what)
            expect(any(f.startswith('docs/old/b.md:1: [1]') for f in found),
                   'an allow-list entry does not admit a forbidden string')
            expect(not any(f.startswith('blobstore/spdk/doc/u.md') for f in found),
                   'the allow-list admits a listed upstream string')
            expect(not any(f.startswith('docs/old/a.md') for f in found),
                   'carried sets: module/... tokens are not checked')
            expect(not any(f.startswith('docs/big-listed.bin') for f in found),
                   'a listed large file passes')
            expect(not any(f.startswith('README.md:2:') for f in found),
                   'globs, {a,b} lists and citations that resolve pass')
            expect(not any(f.startswith('%s:%d:' % (STAGE_LIST, n)) for f in found
                           for n in (3, 4)),
                   'listed repository inputs (a file, a file in a listed directory) pass')

            alone = os.path.join(tmp0, 'alone', 'sp')
            build(alone, False)
            os.remove(os.path.join(os.path.dirname(alone), REPO_MARK))
            c, found = check(alone)
            expect(not found and any('not lie in dnv' in n for n in c.notes),
                   'a folder outside a repository: its [root-inputs] are not looked for, a note')

            empty = os.path.join(tmp, 'empty')
            w(empty, 'scripts/' + CONF_NAME, conf)
            expect(fatal(lambda: check(empty)),
                   'a file list without README.md and scripts/check_portable.py is an error')
            badallow = os.path.join(tmp, 'badallow')
            w(badallow, 'scripts/' + CONF_NAME, conf)
            w(badallow, 'scripts/' + ALLOW_NAME, 'one field only\n')
            expect(fatal(lambda: Config(badallow)), 'a malformed allow-list line is an error')
            old_git_dir = os.environ.get('GIT_DIR')
            os.environ['GIT_DIR'] = os.path.join(tmp0, 'no-such-repository')
            try:
                expect(fatal(lambda: check(clean)), 'a git failure (stray GIT_DIR) is an error, '
                       'not a walk that skips item 4')
            finally:
                if old_git_dir is None:
                    del os.environ['GIT_DIR']
                else:
                    os.environ['GIT_DIR'] = old_git_dir

            if git_run(['--version'], tmp0) is None:
                print('check_portable: self-test: git not found; the git-mode cases were not run')
            else:
                self_test_git(tmp, build, w, check, expect, login)
        finally:
            if old_ceiling is None:
                del os.environ['GIT_CEILING_DIRECTORIES']
            else:
                os.environ['GIT_CEILING_DIRECTORIES'] = old_ceiling
    print('check_portable: self-test %s' % ('passed' if ok else 'FAILED'))
    return 0 if ok else 1


def self_test_git(tmp, build, w, check, expect, login):
    """The git-mode part of the self-test; expect() records the results."""
    g = git
    # a repository that tracks the folder: tracked and untracked files, index modes, item 4
    top = os.path.join(tmp, 'repo')
    sp = os.path.join(top, 'sp')
    os.makedirs(top)
    g(['init', '-q', '.'], top)
    w(top, 'LICENSE', 'licence\n')
    build(sp, False)
    w(sp, 'spdk-26.09/include/spdk/ignored.h', 'ignored ' + login + '\n')
    g(['add', '--', 'LICENSE', 'sp'], top)
    c, found = check(sp)
    for f in found:
        print('check_portable: self-test (clean, git) unexpected: %s' % f)
    expect(not found, 'git mode: a clean folder passes (an ignored file is not checked)')
    expect(not any('item 4 skipped' in n for n in c.notes), 'git mode is used')

    w(top, 'other.txt', 'x\n')
    g(['add', '--', 'other.txt'], top)
    w(sp, 'docs/old/u.md', 'untracked ' + login + '\n')
    w(sp, 'scripts/idx.sh', '#!/bin/sh\ntrue\n')
    os.chmod(os.path.join(sp, 'scripts/idx.sh'), 0o755)
    g(['add', '--', 'sp/scripts/idx.sh'], top)
    g(['update-index', '--chmod=-x', '--', 'sp/scripts/idx.sh'], top)
    g(['update-index', '--add', '--cacheinfo',
       '160000,0123456789012345678901234567890123456789,sp/mirror/sub'], top)
    g(['init', '-q', 'sp/mirror/vendored'], top)
    w(sp, 'mirror/vendored/v.txt', 'x\n')
    w(tmp, 'linktarget', '../../etc/hostname')
    sha = g(['hash-object', '-w', os.path.join(tmp, 'linktarget')], top).decode().strip()
    g(['update-index', '--add', '--cacheinfo', '120000,%s,sp/docs/idxlink' % sha], top)
    os.symlink('../../other.txt', os.path.join(sp, 'docs', 'wtlink'))
    g(['add', '--', 'sp/docs/wtlink'], top)
    c, found = check(sp)
    for prefix, what in [
            ('docs/old/u.md:1: [1]', 'git mode: an untracked file is checked'),
            ('scripts/idx.sh:1: [3]', 'git mode: #! with mode 100644 in the index'),
            ('mirror/sub: [4] gitlink', 'git mode: a gitlink'),
            ('docs/idxlink: [4] symbolic link in the git index leaves',
             'git mode: a symbolic link in the index that leaves the folder'),
            ('docs/wtlink: [3] symbolic link leaves',
             'git mode: a tracked link in the working tree is judged by item 3'),
            ('mirror/vendored: [3] nested git repository',
             'git mode: an untracked nested repository')]:
        expect(any(f.startswith(prefix) for f in found), 'detects: ' + what)
    expect(not any(f.startswith('docs/wtlink: [4]') for f in found),
           'git mode: a link judged by item 3 is not reported again by item 4')
    expect(not any(f.startswith('../') for f in found),
           'git mode: tracked files outside the folder are not checked (LICENSE, other.txt)')

    # a repository around the folder that ignores it: walk, find the leak, skip item 4
    outer = os.path.join(tmp, 'outer')
    os.makedirs(outer)
    g(['init', '-q', '.'], outer)
    w(outer, '.gitignore', '/vendor/\n')
    g(['add', '--', '.gitignore'], outer)
    inner = os.path.join(outer, 'vendor', 'sp')
    build(inner, False)
    w(inner, 'docs/old/leak.md', 'owner ' + login + '\n')
    c, found = check(inner)
    expect(any(f.startswith('docs/old/leak.md:1: [1]') for f in found),
           'a folder that the repository around it ignores is walked and checked')
    expect(any('does not track it' in n for n in c.notes) and
           not any('[4]' in f for f in found), '... and item 4 is skipped with a note')


def main():
    ap = argparse.ArgumentParser(description='Portability check of dataplane/.')
    ap.add_argument('--root', default=DEFAULT_ROOT, help='folder to check (default: the one '
                    'that holds this script)')
    ap.add_argument('--verbose', action='store_true', help='also list the allow-list entries')
    ap.add_argument('--self-test', action='store_true', help='prove that the check fails on '
                    'forbidden content, then exit')
    a = ap.parse_args()
    if a.self_test:
        return self_test()
    root = os.path.abspath(a.root)
    cfg = Config(root)
    checker = Checker(root, cfg, a.verbose)
    checker.run()
    return report(checker, cfg, a.verbose)


if __name__ == '__main__':
    try:
        sys.exit(main())
    except BrokenPipeError:
        sys.exit(1)
    except Fatal as e:
        print('check_portable: error: %s' % e, file=sys.stderr)
        sys.exit(2)
