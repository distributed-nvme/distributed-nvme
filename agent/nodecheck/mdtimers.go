package nodecheck

import (
	"context"
	"path"
	"strings"
)

// mdTimersName is the name of the row of the system's md check timers.
const mdTimersName = "system md check timers"

// mdCheckTimerUnits are the timers by which the distribution's mdadm package
// runs md's check over every md array of the machine, a dnv array among
// them: the first starts a check on each array, the second goes on with one
// the first left unfinished. A controller node masks both (architecture.md,
// Components: invocation reference), since the sp worker schedules md's
// check itself, one group of a pool at a time (dnv-worker.md AR16).
var mdCheckTimerUnits = []string{"mdcheck_start.timer", "mdcheck_continue.timer"}

// systemdUnitDirs are the directories systemd loads a system unit's file
// from, in its order of precedence: the file of a name in an earlier
// directory hides the file of that name in every later one, and an empty
// file or a link to /dev/null there masks the unit.
var systemdUnitDirs = []string{
	"/etc/systemd/system.control",
	"/run/systemd/system.control",
	"/run/systemd/transient",
	"/run/systemd/generator.early",
	"/etc/systemd/system",
	"/etc/systemd/system.attached",
	"/run/systemd/system",
	"/run/systemd/system.attached",
	"/run/systemd/generator",
	"/usr/local/lib/systemd/system",
	"/usr/lib/systemd/system",
	"/lib/systemd/system",
	"/run/systemd/generator.late",
}

// systemdMaskDir is where `systemctl mask` writes a mask that outlasts a
// reboot.
const systemdMaskDir = "/etc/systemd/system"

// unitFile finds the file systemd loads for a unit: the first of its name in
// systemdUnitDirs. found is false when no directory holds one; text is ""
// for an empty file or a link to /dev/null, which is a mask. A read that
// fails is the error, with the path it failed on.
func (c *checker) unitFile(ctx context.Context, unit string) (
	file, text string, found bool, err error) {
	for _, dir := range systemdUnitDirs {
		file = dir + "/" + unit
		text, ok, err := c.readFile(ctx, file)
		if err != nil {
			return file, "", false, err
		}
		if ok {
			return file, text, true, nil
		}
	}
	return "", "", false, nil
}

// mdCheckTimersRow is the requirement that a controller node masks the
// system's md check timers (mdCheckTimerUnits): for each, the file systemd
// loads (unitFile) is a mask, an empty file or a link to /dev/null, outside
// /run, or no directory holds a file of the name, as where the node's mdadm
// ships no such timer. A timer whose file is not a mask warns, and so does
// one masked under /run alone, which a reboot takes away: md's check then
// runs on every array of the node at once beside the worker's schedule,
// also on a group no check suits, and a recovery waits behind it
// (cnagent.md CN12, The md check). The row counts a mask alone, so a timer
// that is disabled, or changed by a drop-in, warns too. It reads the unit
// files, not the running manager: a mask written by hand counts before
// systemd has loaded it. A file that cannot be read warns as not read.
func (c *checker) mdCheckTimersRow(ctx context.Context) Result {
	res := Result{Name: mdTimersName}
	units := strings.Join(mdCheckTimerUnits, " ")
	var masked, absent, open, untilBoot, unread, own []string
	for _, unit := range mdCheckTimerUnits {
		file, text, found, err := c.unitFile(ctx, unit)
		switch {
		case err != nil:
			unread = append(unread, file+": "+err.Error())
		case !found:
			absent = append(absent, unit)
		case text != "":
			open = append(open, unit+" ("+file+")")
			if path.Dir(file) == systemdMaskDir {
				own = append(own, file)
			}
		case strings.HasPrefix(file, "/run/"):
			untilBoot = append(untilBoot, unit+" ("+file+")")
		default:
			masked = append(masked, unit+" ("+file+")")
		}
	}
	fix := "systemctl mask --now " + units + "; the system then checks " +
		"none of the node's own md arrays either, so check those by a " +
		"job of the node's own"
	if len(own) > 0 {
		// systemctl refuses to mask a unit whose own file lies where the
		// mask goes.
		fix = "remove " + strings.Join(own, " and ") + ", then " + fix
	}
	switch {
	case len(open) > 0:
		res.Level = LevelWarn
		res.Detail = "not masked: " + strings.Join(open, ", ") + ": the " +
			"system's md check can run on every md array of the node, " +
			"dnv's among them, beside the check dnv schedules"
		res.Fix = fix
	case len(untilBoot) > 0:
		res.Level = LevelWarn
		res.Detail = "masked until the next boot alone: " +
			strings.Join(untilBoot, ", ")
		res.Fix = fix
	case len(unread) > 0:
		res.Level = LevelWarn
		res.Detail = "not read: " + strings.Join(unread, "; ")
		res.Fix = "read the timers by hand: systemctl is-enabled " + units +
			" prints masked for each one, or finds no such unit, on a " +
			"node set as dnv needs"
	default:
		res.Level = LevelOk
		var parts []string
		if len(masked) > 0 {
			parts = append(parts, "masked: "+strings.Join(masked, ", "))
		}
		if len(absent) > 0 {
			parts = append(parts, "not installed: "+
				strings.Join(absent, ", ")+" (a check another job of the "+
				"system runs is not read)")
		}
		res.Detail = strings.Join(parts, "; ")
	}
	return res
}
