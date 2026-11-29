package nodecheck

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/distributed-nvme/distributed-nvme/agent"
	"github.com/distributed-nvme/distributed-nvme/common"
)

// wcacheName is the write cache row's name, and wcacheCheckFile the file the
// row puts its loop device over: in the cn agent's own folder
// (common.CnWcacheDir), under a name the agent never uses, so neither the
// agent's file nor its loop device is touched.
const (
	wcacheName      = "write cache device"
	wcacheCheckFile = common.CnWcacheDir + "/wcache-check"
)

// wcacheRow tries what a cn agent does to make the loop device whose write
// cache a td's dm-error reports (cnagent.md CN15): it makes the agent's
// folder when it is not there, writes a file of the device's size in it,
// puts a loop device over the file with `losetup --find --show`, and reads
// the device as the agent judges it: its number, the file behind it, its
// size and a write cache that reads "write back". Then it detaches every
// loop device over the file (`losetup -j`, so a make the check's end cut
// short leaves none either), removes the file, and removes the folder if it
// made it, on a context a signal does not cancel. A step that fails fails
// the row with the step and its error, and so does a cleanup that fails,
// naming what is left. Reason: while the agent cannot make the device, its
// td's dm-errors report no write cache, and a host that connects meanwhile
// reads its path as having none, so after a failover onto it its fsyncs
// send no flush; a folder root cannot write, a file system whose loop
// devices read "write through", or a loop device the kernel will not give
// shows here before the agent runs.
func (c *checker) wcacheRow(ctx context.Context) Result {
	res := Result{Name: wcacheName}
	cmd := agent.NewCmd(c.env.Oc)
	fail := func(detail string) Result {
		res.Level = LevelFail
		res.Detail = detail
		res.Fix = "let root write " + common.CnWcacheDir + " on a file " +
			"system whose loop devices read \"write back\", and make a " +
			"loop device over a file there (modprobe loop; losetup --find " +
			"--show <file>); until the agent can, its standbys' devices " +
			"report no write cache"
		return res
	}
	_, there, err := c.readDir(ctx, common.CnWcacheDir)
	if err != nil {
		return fail("listing " + common.CnWcacheDir + ": " + err.Error())
	}
	if err := cmd.RunOk(ctx, "mkdir", "-p", common.CnWcacheDir); err != nil {
		return fail(err.Error())
	}
	cleanup := func() []string {
		cctx := context.WithoutCancel(ctx)
		var left []string
		out, stderr, _, err := cmd.Run(cctx, "losetup", "-j",
			wcacheCheckFile, "--noheadings", "--output", "NAME")
		if err != nil {
			left = append(left, "the loop devices over "+wcacheCheckFile+
				" ("+err.Error()+": "+strings.TrimSpace(stderr)+")")
		}
		for _, dev := range strings.Fields(out) {
			if err := cmd.RunOk(cctx, "losetup", "-d", dev); err != nil {
				left = append(left, dev+" ("+err.Error()+")")
			}
		}
		if err := cmd.RunOk(cctx, "rm", "-f", wcacheCheckFile); err != nil {
			left = append(left, wcacheCheckFile+" ("+err.Error()+")")
		}
		if !there {
			if err := cmd.RunOk(cctx, "rmdir",
				common.CnWcacheDir); err != nil {
				left = append(left, common.CnWcacheDir+" ("+err.Error()+")")
			}
		}
		return left
	}
	detail := c.wcacheTry(ctx, cmd)
	if left := cleanup(); len(left) > 0 {
		if detail == "" {
			detail = "made a loop device over " + wcacheCheckFile
		}
		return fail(detail + "; left: " + strings.Join(left, "; "))
	}
	if detail != "" {
		return fail(detail)
	}
	res.Level = LevelOk
	res.Detail = "made and removed a loop device with a write cache over " +
		"a file in " + common.CnWcacheDir
	return res
}

// wcacheTry is wcacheRow's make and reads: "" when the loop device it made
// reads as the agent wants it, else the step that failed and why.
func (c *checker) wcacheTry(ctx context.Context, cmd *agent.Cmd) string {
	cctx, cancel := agent.CmdCtx(ctx)
	err := c.env.Oc.WriteFile(cctx, wcacheCheckFile,
		string(make([]byte, common.CnWcacheFileBytes)))
	cancel()
	if err != nil {
		return "writing " + wcacheCheckFile + ": " + err.Error()
	}
	out, stderr, _, err := cmd.Run(ctx, "losetup", "--find", "--show",
		wcacheCheckFile)
	if err != nil {
		return fmt.Sprintf("losetup --find --show %s: %v: %s",
			wcacheCheckFile, err, strings.TrimSpace(stderr))
	}
	dev := strings.TrimSpace(out)
	cctx, cancel = agent.CmdCtx(ctx)
	devNo, err := c.env.Oc.ReadDevNo(cctx, dev)
	cancel()
	if err != nil {
		return "reading the loop device " + dev + ": " + err.Error()
	}
	dir := "/sys/dev/block/" + devNo
	back, _, err := c.readFile(ctx, dir+"/loop/backing_file")
	if err != nil || strings.TrimSpace(back) != wcacheCheckFile {
		return fmt.Sprintf("the loop device %s is not over %s (%q, %v)",
			dev, wcacheCheckFile, strings.TrimSpace(back), err)
	}
	size, _, err := c.readFile(ctx, dir+"/size")
	sectors, convErr := strconv.ParseUint(strings.TrimSpace(size), 10, 64)
	if err != nil || convErr != nil || sectors < common.DmErrorWcSectors {
		return fmt.Sprintf("the loop device %s reads %q sectors (%v), "+
			"want %d or more", dev, strings.TrimSpace(size), err,
			common.DmErrorWcSectors)
	}
	wc, _, err := c.readFile(ctx, dir+"/queue/write_cache")
	if err != nil || strings.TrimSpace(wc) != "write back" {
		return fmt.Sprintf("the loop device %s reads write cache %q (%v), "+
			"want \"write back\"", dev, strings.TrimSpace(wc), err)
	}
	return ""
}
