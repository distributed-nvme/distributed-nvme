package csi

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The shipped example storage class, deploy/storageclass.yaml, names the
// driver and parameters that parseParams takes, each of the three: a
// manifest whose parameters the plugin refuses would fail every claim made
// from it (csi.md, The volume model).
func TestShippedStorageClassParamsParse(t *testing.T) {
	path := filepath.Join("..", "deploy", "storageclass.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The manifest's top-level keys and its parameters block, one
	// "key: value" a line, a quoted value unquoted.
	top := map[string]string{}
	params := map[string]string{}
	inParams := false
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" ||
			strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		indented := line[0] == ' '
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			t.Fatalf("%s: line %q is no key", path, line)
		}
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch {
		case !indented:
			top[key] = value
			inParams = key == "parameters"
		case inParams:
			params[key] = value
		}
	}
	if top["kind"] != "StorageClass" || top["provisioner"] != DriverName {
		t.Errorf("%s: kind %q, provisioner %q, want StorageClass and %s",
			path, top["kind"], top["provisioner"], DriverName)
	}
	for _, key := range []string{paramCluster, paramLegs, paramCntlrs} {
		if _, ok := params[key]; !ok {
			t.Errorf("%s names no %s", path, key)
		}
	}
	if _, err := parseParams(params); err != nil {
		t.Errorf("%s: parameters %v: %v", path, params, err)
	}
}

// The shipped modules-load file of a host, deploy/modules-load.d/dnv-host.conf,
// names the one module that the node plugin's start check tells a node with
// no NVMe over Fabrics device to load and to name in a modules-load file
// (csi.md CSI13), and no other.
func TestShippedHostModulesLoadMatchesTheFix(t *testing.T) {
	f := newFakeNode()
	delete(f.files, fabricsDevice)
	err := checkHostKernel(t.Context(), f.client())
	if err == nil {
		t.Fatal("checkHostKernel took a node with no fabrics device")
	}
	m := regexp.MustCompile("run `modprobe ([a-z0-9_-]+)`").
		FindStringSubmatch(err.Error())
	if m == nil {
		t.Fatalf("the fix names no module to load: %v", err)
	}
	want := strings.ReplaceAll(m[1], "-", "_")
	path := filepath.Join("..", "deploy", "modules-load.d", "dnv-host.conf")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		got = append(got, strings.ReplaceAll(strings.Fields(line)[0], "-", "_"))
	}
	if len(got) != 1 || got[0] != want {
		t.Errorf("dnv-host.conf names %v, want only %s, the module the "+
			"start check's fix names", got, want)
	}
}
