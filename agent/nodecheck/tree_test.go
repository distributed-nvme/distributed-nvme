package nodecheck

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/distributed-nvme/distributed-nvme/common"
)

// tree is a modelled node for the node check and the gather: files and
// directories by path, and each command's answer by its command line. A
// directory exists when it is named in dirs or a file or directory lies
// under it. Every in-process read and every command is recorded.
type tree struct {
	mu    sync.Mutex
	files map[string]string
	dirs  map[string]bool
	errs  map[string]error
	cmds  map[string]cmdAnswer
	euid  int
	// devNos are the block devices by path, with their numbers; a file of
	// files that is not among them is no block device.
	devNos map[string]string
	// binds are the answers of a TCP bind by address: nil for an address
	// the machine holds; an address not named is one it does not hold.
	binds map[string]error

	reads    []string
	commands []string
	written  map[string]string
	// modes is the mode a chmod gave each path, and writtenAt each path
	// WriteFile wrote, in order.
	modes     map[string]string
	writtenAt []string
}

type cmdAnswer struct {
	stdout, stderr string
	code           int
}

func newTree() *tree {
	return &tree{files: map[string]string{}, dirs: map[string]bool{},
		errs: map[string]error{}, cmds: map[string]cmdAnswer{},
		devNos: map[string]string{}, binds: map[string]error{},
		written: map[string]string{}, modes: map[string]string{}}
}

func (t *tree) cmd(line string, stdout, stderr string, code int) {
	t.cmds[line] = cmdAnswer{stdout, stderr, code}
}

func notThere(path string) error {
	return &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
}

func (t *tree) readFile(path string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reads = append(t.reads, "read "+path)
	if err := t.errs[path]; err != nil {
		return "", err
	}
	data, ok := t.files[path]
	if !ok {
		return "", notThere(path)
	}
	return data, nil
}

func (t *tree) readDir(path string) ([]string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reads = append(t.reads, "list "+path)
	if err := t.errs[path]; err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	prefix := path + "/"
	for _, all := range []map[string]bool{t.dirs, keys(t.files)} {
		for p := range all {
			if rest, ok := strings.CutPrefix(p, prefix); ok && rest != "" {
				seen[strings.SplitN(rest, "/", 2)[0]] = true
			}
		}
	}
	if len(seen) == 0 && !t.dirs[path] {
		return nil, notThere(path)
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

func keys(m map[string]string) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

func (t *tree) run(name string, args []string) (string, string, int, error) {
	line := strings.TrimSpace(name + " " + strings.Join(args, " "))
	t.mu.Lock()
	t.commands = append(t.commands, line)
	t.mu.Unlock()
	if out, code, handled := t.fileCommand(name, args); handled {
		if code != 0 {
			return "", out, code, fmt.Errorf("exit status %d", code)
		}
		return out, "", 0, nil
	}
	answer, ok := t.cmds[line]
	if !ok {
		// A tool that is not installed never starts, as RunCommand says.
		return "", "", -1, fmt.Errorf("exec: %q: %w", name,
			common.ErrCommandNotFound)
	}
	if answer.code != 0 {
		return answer.stdout, answer.stderr, answer.code,
			fmt.Errorf("exit status %d", answer.code)
	}
	return answer.stdout, answer.stderr, 0, nil
}

// fileCommand answers the commands that act on the tree's files: the
// gather's removal of its outputs, its archive's private directory, mode
// and move, and the tail of a log file. A move onto a directory of the tree
// puts the file inside it, as mv does, but with -T, where mv refuses.
func (t *tree) fileCommand(name string, args []string) (string, int,
	bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch name {
	case "rm", "rmdir":
		return "", 0, true
	case "mkdir":
		t.dirs[args[len(args)-1]] = true
		return "", 0, true
	case "mktemp":
		return strings.Replace(args[len(args)-1], "XXXXXX", "abc123", 1) +
			"\n", 0, true
	case "chmod":
		t.modes[args[1]] = args[0]
		return "", 0, true
	case "mv":
		from, to := args[len(args)-2], args[len(args)-1]
		if t.dirs[strings.TrimSuffix(to, "/")] {
			if slices.Contains(args, "-T") {
				return "mv: cannot overwrite directory '" + to +
					"' with non-directory", 1, true
			}
			to = strings.TrimSuffix(to, "/") + "/" + path.Base(from)
		}
		t.written[to] = t.written[from]
		t.modes[to] = t.modes[from]
		delete(t.written, from)
		return "", 0, true
	case "tail":
		data := t.files[args[len(args)-1]]
		n, _ := strconv.Atoi(args[1])
		if len(data) > n {
			data = data[len(data)-n:]
		}
		return data, 0, true
	}
	return "", 0, false
}

func (t *tree) env() Env {
	return Env{
		Oc:   t.osClient(),
		Euid: func() int { return t.euid },
		Now: func() time.Time {
			return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		},
	}
}

func (t *tree) osClient() *common.FakeOsClient {
	return &common.FakeOsClient{
		RunCommandFn: func(_ context.Context, name string, args []string,
			_ string) (string, string, int, error) {
			return t.run(name, args)
		},
		ReadFileFn: func(_ context.Context, path string) (string, error) {
			return t.readFile(path)
		},
		ReadDirFn: func(_ context.Context, path string) ([]string, error) {
			return t.readDir(path)
		},
		ReadDevNoFn: func(_ context.Context, path string) (string, error) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.reads = append(t.reads, "devno "+path)
			if err := t.errs[path]; err != nil {
				return "", err
			}
			if devNo, ok := t.devNos[path]; ok {
				return devNo, nil
			}
			if _, ok := t.files[path]; ok {
				return "", &fs.PathError{Op: "stat", Path: path,
					Err: syscall.ENOTBLK}
			}
			return "", notThere(path)
		},
		BindTcpFn: func(_ context.Context, host string) error {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.reads = append(t.reads, "bind "+host)
			if err, ok := t.binds[host]; ok {
				return err
			}
			return fmt.Errorf("bind tcp %s: %w", host,
				os.NewSyscallError("bind", syscall.EADDRNOTAVAIL))
		},
		ReadMtimeFn: func(_ context.Context, path string) (time.Time,
			error) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.reads = append(t.reads, "mtime "+path)
			return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil
		},
		WriteFileFn: func(_ context.Context, path, data string) error {
			t.mu.Lock()
			defer t.mu.Unlock()
			if err := t.errs[path]; err != nil {
				return err
			}
			t.written[path] = data
			t.writtenAt = append(t.writtenAt, path)
			return nil
		},
	}
}

// labRelease is the kernel release of the lab's guests.
const labRelease = "7.0.0-42-generic"

// nodeTree is a node as root, with its kernel release, host name and
// distribution.
func nodeTree() *tree {
	t := newTree()
	t.files["/proc/sys/kernel/osrelease"] = labRelease + "\n"
	t.files["/proc/sys/kernel/hostname"] = "cn2\n"
	t.files["/etc/os-release"] = "PRETTY_NAME=\"Ubuntu 26.04 LTS\"\n"
	t.euid = 0
	return t
}
