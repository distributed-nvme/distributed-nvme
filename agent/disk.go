package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
)

// sysDevBlockDir is the sysfs directory that names every block device by
// its number.
const sysDevBlockDir = "/sys/dev/block"

// sysfsSectorSize is the unit of a block device's sysfs "size" file, 512
// bytes whatever the device's own block size.
const sysfsSectorSize = 512

// DiskSizes is what Cmd.DiskSizes reads of a block device. A size whose read
// did not answer is 0.
type DiskSizes struct {
	// Bytes is the device's size in bytes.
	Bytes uint64
	// LogicalBlock is the device's logical block size in bytes: the
	// smallest unit its IO can address.
	LogicalBlock uint64
}

// DiskSizes reads a block device's byte size and its logical block size in
// the agent's own process, with no dnv_tgt call and no command: the number
// of the device dev names, once, then two files sysfs keeps under that
// number. The size is the "size" file, which counts 512-byte sectors
// whatever the device's block size, the file `lsblk` reads the size from.
// The logical block size is queue/logical_block_size, read as queueValue
// says. The two reads stand apart: one that fails leaves its size 0 and
// keeps the other's answer, and the error names every read that failed. A
// number read that fails fails both. A failure is never a size: a device
// that is not there, a read that did not answer, a file that is not there,
// a value that is not a number.
func (c *Cmd) DiskSizes(ctx context.Context, dev string) (DiskSizes, error) {
	devNo, err := c.readDevNo(ctx, dev)
	if err != nil {
		return DiskSizes{}, err
	}
	dir := sysDevBlockDir + "/" + devNo
	var sizes DiskSizes
	sectors, sizeErr := c.diskSectors(ctx, dev, devNo, dir)
	if sizeErr == nil {
		sizes.Bytes = sectors * sysfsSectorSize
	}
	block, blockErr := c.queueValue(ctx, dev, devNo, dir,
		"logical_block_size", "block size",
		func(size uint64) bool { return size != 0 })
	if blockErr == nil {
		sizes.LogicalBlock = block
	}
	return sizes, errors.Join(sizeErr, blockErr)
}

// The two texts of a block device's queue/write_cache: the device reports a
// volatile write cache, or none.
const (
	WriteCacheBack    = "write back"
	WriteCacheThrough = "write through"
)

// WriteCache reads what a block device reports of its volatile write cache,
// WriteCacheBack or WriteCacheThrough, in the agent's own process, as
// DiskSizes reads its sizes: the number of the device dev names, then its
// queue/write_cache, which a partition reads through its disk's directory
// (queuePath) and a device-mapper or md device in its own queue/, as lsblk
// resolves them. A failure is never a value: a number read that fails, a
// file that is not there, a read that did not answer, a text that is
// neither of the two.
func (c *Cmd) WriteCache(ctx context.Context, dev string) (string, error) {
	devNo, err := c.readDevNo(ctx, dev)
	if err != nil {
		return "", err
	}
	dir := sysDevBlockDir + "/" + devNo
	_, partition, err := c.readAttrStrict(ctx, dir+"/partition")
	if err != nil {
		return "", err
	}
	path := queuePath(dir, partition, "write_cache")
	text, ok, err := c.readAttrStrict(ctx, path)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("block device %s (%s) has no %s", dev, devNo,
			path)
	}
	if text != WriteCacheBack && text != WriteCacheThrough {
		return "", fmt.Errorf("%s reads %q, neither %q nor %q", path, text,
			WriteCacheBack, WriteCacheThrough)
	}
	return text, nil
}

// diskSectors reads the "size" file of the block device whose sysfs
// directory is dir: its size in 512-byte sectors.
func (c *Cmd) diskSectors(
	ctx context.Context,
	dev string,
	devNo string,
	dir string,
) (uint64, error) {
	path := dir + "/size"
	text, ok, err := c.readAttrStrict(ctx, path)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("block device %s (%s) is not there", dev, devNo)
	}
	sectors, parseErr := strconv.ParseUint(text, 10, 64)
	if parseErr != nil {
		return 0, fmt.Errorf("%s reads %q, not a size", path, text)
	}
	return sectors, nil
}

// queueValue reads the number in the file name of the queue/ directory of
// the block device whose sysfs directory is dir; a text that is no number,
// or a number valid refuses, is an error naming it as no what. sysfs keeps
// the queue/ directory of a whole disk alone: a partition has no queue/,
// and its own directory lies in its disk's. So a partition, which a
// "partition" file in dir marks, is read through dir + "/..": the kernel
// follows the link that dir is, /sys/dev/block/<devNo>, to the partition's
// directory and resolves ".." from there, which is the disk's directory.
// The path is joined by hand and never cleaned as text (path.Clean,
// filepath.Join): that drops the link and the step with it, and reads
// /sys/dev/block/queue, which is not there. A read of the "partition" file
// that did not answer is an error, since it cannot say where the value is.
func (c *Cmd) queueValue(
	ctx context.Context,
	dev string,
	devNo string,
	dir string,
	name string,
	what string,
	valid func(uint64) bool,
) (uint64, error) {
	_, partition, err := c.readAttrStrict(ctx, dir+"/partition")
	if err != nil {
		return 0, err
	}
	path := queuePath(dir, partition, name)
	text, ok, err := c.readAttrStrict(ctx, path)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("block device %s (%s) has no %s", dev, devNo,
			path)
	}
	value, parseErr := strconv.ParseUint(text, 10, 64)
	if parseErr != nil || !valid(value) {
		return 0, fmt.Errorf("%s reads %q, not a %s", path, text, what)
	}
	return value, nil
}

// queuePath is the path of the file name of the queue/ directory that holds
// the values of the block device whose sysfs directory is dir: its own, or
// for a partition its disk's (queueValue).
func queuePath(dir string, partition bool, name string) string {
	if partition {
		return dir + "/../queue/" + name
	}
	return dir + "/queue/" + name
}

// readAttrStrict reads a sysfs file in the agent's own process
// (OsClient.ReadFile) on a ctx carrying the soft timeout, its text
// whitespace-stripped, under the "did not answer" rule: ok is false only
// for a genuine absence (fs.ErrNotExist), and every other failure is an
// error naming the read, "read <path>: <cause>", never an absence.
func (b *osBase) readAttrStrict(
	ctx context.Context,
	path string,
) (string, bool, error) {
	cctx, cancel := cmdCtx(ctx)
	defer cancel()
	data, err := b.oc.ReadFile(cctx, path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("read %s: %w", path, err)
	}
	return strings.TrimSpace(data), true, nil
}

// readDevNo reads the number of the block device at path, "major:minor", in
// the agent's own process (OsClient.ReadDevNo) on a ctx carrying the soft
// timeout. Every failure is an error naming the read, "device number of
// <path>: <cause>", a missing path's as well: its callers, Cmd.DiskSizes
// and Cmd.WriteCache, report a device that is not there as a read that
// failed.
func (b *osBase) readDevNo(ctx context.Context, path string) (string, error) {
	cctx, cancel := cmdCtx(ctx)
	defer cancel()
	devNo, err := b.oc.ReadDevNo(cctx, path)
	if err != nil {
		return "", fmt.Errorf("device number of %s: %w", path, err)
	}
	return devNo, nil
}
