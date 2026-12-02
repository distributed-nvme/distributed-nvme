package nodecheck

import (
	"strings"
	"syscall"
	"testing"
)

// TestSystemMdCheckTimersRow pins the controller node's row of the system's
// md check timers (dnagent.md CM5): each timer's unit file, the first of its
// name in systemd's order of directories, is a mask, an empty file or a link
// to /dev/null, outside /run, or no directory holds one; anything else
// warns, with the mask command as its fix, and a file that cannot be read
// warns as not read. A disk node has no such row.
func TestSystemMdCheckTimersRow(t *testing.T) {
	const (
		row   = "system md check timers"
		start = "mdcheck_start.timer"
		cont  = "mdcheck_continue.timer"
		etc   = "/etc/systemd/system/"
		run   = "/run/systemd/system/"
		lib   = "/usr/lib/systemd/system/"
		stock = "[Timer]\nOnCalendar=daily\nPersistent=true\n"
		mask  = "systemctl mask --now mdcheck_start.timer mdcheck_continue.timer"
	)
	// shipped is a node whose mdadm ships both timers, neither masked.
	shipped := func(tr *tree) {
		for _, dir := range []string{etc, run, lib,
			"/etc/systemd/system.control/"} {
			delete(tr.files, dir+start)
			delete(tr.files, dir+cont)
		}
		tr.files[lib+start] = stock
		tr.files[lib+cont] = stock
	}
	for _, tc := range []struct {
		name   string
		change func(*tree)
		level  Level
		detail []string
		fix    []string
	}{
		{"both masked", func(tr *tree) {
			tr.files[etc+start] = ""
			tr.files[etc+cont] = ""
		}, LevelOk, []string{"masked: " + start + " (" + etc + start + "), " +
			cont + " (" + etc + cont + ")"}, nil},
		{"no timer shipped", func(tr *tree) {
			delete(tr.files, lib+start)
			delete(tr.files, lib+cont)
		}, LevelOk, []string{"not installed: " + start + ", " + cont}, nil},
		{"neither masked", func(*tree) {}, LevelWarn,
			[]string{"not masked: " + start + " (" + lib + start + "), " +
				cont + " (" + lib + cont + ")", "dnv's among them"},
			[]string{mask, "the node's own md arrays"}},
		{"one masked", func(tr *tree) { tr.files[etc+start] = "" },
			LevelWarn, []string{"not masked: " + cont + " (" + lib + cont +
				"):"}, []string{mask}},
		{"masked under /run alone", func(tr *tree) {
			tr.files[run+start] = ""
			tr.files[run+cont] = ""
		}, LevelWarn, []string{"masked until the next boot alone: " + start +
			" (" + run + start + ")"}, []string{mask}},
		{"masked in /etc over a mask under /run", func(tr *tree) {
			for _, unit := range []string{start, cont} {
				tr.files[etc+unit] = ""
				tr.files[run+unit] = ""
			}
		}, LevelOk, []string{"masked: " + start + " (" + etc + start + ")"},
			nil},
		{"the node's own unit file where the mask goes", func(tr *tree) {
			tr.files[etc+start] = stock
			tr.files[etc+cont] = ""
		}, LevelWarn, []string{"not masked: " + start + " (" + etc + start +
			")"}, []string{"remove " + etc + start + ", then " + mask}},
		{"a file of one line end is no mask", func(tr *tree) {
			tr.files[etc+start] = "\n"
			tr.files[etc+cont] = ""
		}, LevelWarn, []string{"not masked: " + start}, []string{mask}},
		{"a file in an earlier directory hides the mask", func(tr *tree) {
			tr.files[etc+start] = ""
			tr.files[etc+cont] = ""
			tr.files["/etc/systemd/system.control/"+cont] = stock
		}, LevelWarn, []string{"not masked: " + cont +
			" (/etc/systemd/system.control/" + cont + ")"}, []string{mask}},
		{"a unit file not read", func(tr *tree) {
			tr.files[etc+cont] = ""
			tr.errs[etc+start] = syscall.EIO
		}, LevelWarn, []string{"not read: " + etc + start + ": "},
			[]string{"by hand", "systemctl is-enabled " + start + " " + cont}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := labTree()
			shipped(tr)
			tc.change(tr)
			res, ok := resultNamed(t, runCheck(t, tr, RoleCn), row)
			if !ok {
				t.Fatalf("a controller node's check has no %q row", row)
			}
			if res.Level != tc.level {
				t.Fatalf("%s is %s (%s), want %s", row, res.Level,
					res.Detail, tc.level)
			}
			for _, want := range tc.detail {
				if !strings.Contains(res.Detail, want) {
					t.Errorf("detail %q does not say %q", res.Detail, want)
				}
			}
			for _, want := range tc.fix {
				if !strings.Contains(res.Fix, want) {
					t.Errorf("fix %q does not say %q", res.Fix, want)
				}
			}
			if (res.Level == LevelOk) != (res.Fix == "") {
				t.Errorf("%s is %s with the fix %q", row, res.Level, res.Fix)
			}
			if _, ok := resultNamed(t, runCheck(t, tr, RoleDn), row); ok {
				t.Errorf("a disk node's check reads %q", row)
			}
		})
	}
}
