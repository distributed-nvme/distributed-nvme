# SPDX-License-Identifier: MIT
# Copyright (c) 2026 dnv authors
"""Atomic JSON files: the record's file (model.Record, <case>/etcd.json), the World's start-up
configs, the DN agents' wrap files and flow.json are written with atomic_write_json (a temporary
file, fsync, rename, fsync of the folder) and read with read_json; fsync_dir makes a folder's
entries durable (also after the World deletes an agent's local store files).
"""

import json
import os


# -- atomic files -------------------------------------------------------------------------------

def fsync_dir(folder):
    """fsync of the folder itself (its entries: a rename or an unlink in it made durable)."""
    fd = os.open(folder, os.O_RDONLY | getattr(os, 'O_DIRECTORY', 0))
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def atomic_write_json(path, obj):
    """Write obj as JSON to path: a temporary file, fsync, rename, fsync of the folder."""
    folder = os.path.dirname(os.path.abspath(path))
    os.makedirs(folder, exist_ok=True)
    tmp = '%s.tmp.%d' % (path, os.getpid())
    with open(tmp, 'w') as f:
        json.dump(obj, f, indent=1, sort_keys=True)
        f.write('\n')
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, path)
    fsync_dir(folder)


def read_json(path, default=None):
    try:
        with open(path) as f:
            return json.load(f)
    except FileNotFoundError:
        return default
