The lvol bdev module now tracks the loads of lvol stores in progress, from the start of the load
until the opens of its lvols are over. A hot-remove of the base bdev during a load used to be lost
(the load then kept the base open for ever, and the removal never finished), or, while the lvols
were opening, freed lvols under their opens. Now it is recorded on the load: once lib/lvol has
loaded the store and every lvol open is over, the store is unloaded, abandoned, and the load fails
with -ENODEV. An examine of a bdev whose load is in progress is skipped; an unload or a delete of a
store whose lvols are still opening, or a delete of one of its lvols, is refused with -EBUSY; and
the module's shutdown waits for the loads in progress. An lvol open that fails for lack of memory is
retried even when no other open is in flight. An unload with abandon abandons the store even when
the unload is refused.
