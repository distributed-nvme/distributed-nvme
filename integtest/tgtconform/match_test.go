package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func mustDecode(t *testing.T, s string) value {
	t.Helper()
	v, err := decode([]byte(s))
	if err != nil {
		t.Fatalf("decode %s: %v", s, err)
	}
	return v
}

// TestMatchLanguage holds each rule of the expectation language to a case
// that matches and one that does not.
func TestMatchLanguage(t *testing.T) {
	for _, c := range []struct {
		pattern, answer string
		ok              bool
	}{
		{`1`, `1.0`, true},
		{`1`, `2`, false},
		{`"a"`, `"a"`, true},
		{`null`, `null`, true},
		{`null`, `0`, false},
		{`{"a": 1}`, `{"a": 1, "b": 2}`, true},
		{`{"a": 1, "c": 3}`, `{"a": 1, "b": 2}`, false},
		{`{"a": {"b": true}}`, `{"a": {"b": true, "c": 1}}`, true},
		{`[1, 2]`, `[1, 2]`, true},
		{`[1, 2]`, `[1, 2, 3]`, false},
		{`[{"a": 1}]`, `[{"a": 1, "z": 0}]`, true},
		{`{"$eq": {"a": 1}}`, `{"a": 1}`, true},
		{`{"$eq": {"a": 1}}`, `{"a": 1, "b": 2}`, false},
		{`{"$ne": "1b4e28ba-2fa1-41d2-883f-0016d3cca427"}`, `"2c5f39cb-3fb2-42e3-994f-1127e4ddb538"`, true},
		{`{"$ne": "1b4e28ba-2fa1-41d2-883f-0016d3cca427"}`, `"1b4e28ba-2fa1-41d2-883f-0016d3cca427"`, false},
		{`{"$ne": 1}`, `1.0`, false},
		{`{"$ne": {"a": 1}}`, `{"a": 1, "b": 2}`, true},
		{`{"a": {"$ne": null}}`, `{}`, false},
		{`{"$type": "uuid", "$ne": "1b4e28ba-2fa1-41d2-883f-0016d3cca427"}`, `"x"`, false},
		{`{"b": {"$absent": true}}`, `{"a": 1}`, true},
		{`{"a": {"$absent": true}}`, `{"a": null}`, false},
		{`{"a": {"$present": true}}`, `{"a": null}`, true},
		{`{"a": {"$present": true}}`, `{}`, false},
		{`{"$type": "uuid"}`, `"1b4e28ba-2fa1-41d2-883f-0016d3cca427"`, true},
		{`{"$type": "uuid"}`, `"1B4E28BA-2FA1-41D2-883F-0016D3CCA427"`, false},
		{`{"$type": "number"}`, `"1"`, false},
		{`{"$type": "null"}`, `null`, true},
		{`{"$type": "array", "$len": 2}`, `[1, 2]`, true},
		{`{"$len": 3}`, `"abc"`, true},
		{`{"$len": 1}`, `{"a": 1, "b": 2}`, false},
		{`{"$contains": "missing:"}`, `"start refused: healthy legs missing: x"`, true},
		{`{"$contains": "Missing"}`, `"missing"`, false},
		{`{"$ge": 10000, "$le": 14999}`, `10000`, true},
		{`{"$gt": 0}`, `0`, false},
		{`{"$lt": 18446744073709551615}`, `18446744073709551614`, true},
		{`{"$in": ["resetting", "failed"]}`, `"failed"`, true},
		{`{"$in": ["resetting", "failed"]}`, `"enabled"`, false},
		{`{"$has": {"a": 1}}`, `[{"a": 2}, {"a": 1}]`, true},
		{`{"$has": {"a": 1}}`, `[{"a": 2}]`, false},
		{`{"$none": {"bdev": "leg1"}}`, `[{"bdev": "leg0"}, {"bdev": null}]`, true},
		{`{"$none": {"bdev": "leg1"}}`, `[{"bdev": "leg1"}]`, false},
		{`{"$all": {"state": "enabled"}}`, `[{"state": "enabled"}, {"state": "enabled"}]`, true},
		{`{"$all": {"state": "enabled"}}`, `[{"state": "enabled"}, {"state": "failed"}]`, false},
		{`{"$includes": ["a", "b"]}`, `["b", "c", "a"]`, true},
		{`{"$includes": ["a", "b"]}`, `["a", "c"]`, false},
		{`{"$includes": [{"m": 1}], "$none": "x"}`, `[{"m": 1}]`, true},
	} {
		p := mustDecode(t, c.pattern)
		if err := checkPattern(p); err != nil {
			t.Errorf("pattern %s: %v", c.pattern, err)
			continue
		}
		why := match(p, mustDecode(t, c.answer), true, "")
		if (why == "") != c.ok {
			t.Errorf("pattern %s, answer %s: matched %t (%s), want %t", c.pattern, c.answer,
				why == "", why, c.ok)
		}
	}
}

// TestMatchSaysWhere names the path of the first difference.
func TestMatchSaysWhere(t *testing.T) {
	why := match(mustDecode(t, `[{"legs": [{"state": "healthy"}, {"state": "out"}]}]`),
		mustDecode(t, `[{"legs": [{"state": "healthy"}, {"state": "filling"}]}]`), true, "")
	if !strings.Contains(why, "result[0].legs[1].state") || !strings.Contains(why, `"filling"`) {
		t.Errorf("why %q names neither the path nor the value", why)
	}
}

// TestCheckPatternRefusesBrokenPatterns keeps a broken expectation from
// loading.
func TestCheckPatternRefusesBrokenPatterns(t *testing.T) {
	for _, p := range []string{
		`{"$nosuch": 1}`,
		`{"$eq": 1, "a": 2}`,
		`{"$ne": 1, "a": 2}`,
		`{"$nE": 1}`,
		`{"$type": "uuid4"}`,
		`{"$len": "2"}`,
		`{"$ge": true}`,
		`{"$contains": 1}`,
		`{"$in": 1}`,
		`{"$includes": []}`,
		`{"$present": true, "$absent": true}`,
		`{"$absent": false}`,
		`{"a": [{"$has": {"$bad": 1}}]}`,
	} {
		if checkPattern(mustDecode(t, p)) == nil {
			t.Errorf("pattern %s loads", p)
		}
	}
	for _, p := range []string{`{"$ge": "${free}"}`, `{"$in": "${states}"}`, `{"$ne": "${inst0}"}`} {
		if err := checkPattern(mustDecode(t, p)); err != nil {
			t.Errorf("pattern %s with a variable: %v", p, err)
		}
	}
}

// TestSubstitute replaces a whole-string reference by the variable's value,
// of any type, and a reference inside a string by its text.
func TestSubstitute(t *testing.T) {
	vars := map[string]json.RawMessage{
		"n":   json.RawMessage(`42`),
		"s":   json.RawMessage(`"leg0"`),
		"obj": json.RawMessage(`{"a": [1]}`),
	}
	out, err := substitute(json.RawMessage(
		`{"a": "${n}", "b": "x-${s}-${n}", "c": ["${obj}"], "d": "$n", "e": 1.5}`), vars)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"a":42,"b":"x-leg0-42","c":[{"a":[1]}],"d":"$n","e":1.5}`
	if !equal(mustDecode(t, string(out)), mustDecode(t, want)) {
		t.Errorf("substitute: %s, want %s", out, want)
	}
	if _, err := substitute(json.RawMessage(`{"a": "${none}"}`), vars); err == nil {
		t.Errorf("an unknown variable substitutes")
	}
	if _, err := substitute(json.RawMessage(`{"a": "x${none}"}`), vars); err == nil {
		t.Errorf("an unknown variable inside a string substitutes")
	}
	if got := substituteText("bdev ${s} and ${none}", vars); got != "bdev leg0 and ${none}" {
		t.Errorf("substituteText: %q", got)
	}
}

// TestLookup reads the paths a step's save names.
func TestLookup(t *testing.T) {
	v := mustDecode(t, `{"slots": [{"term": 3}, {"term": 4}], "id": 7}`)
	for path, want := range map[string]string{
		"":              `{"slots": [{"term": 3}, {"term": 4}], "id": 7}`,
		"id":            `7`,
		"slots[1].term": `4`,
		"slots[0]":      `{"term": 3}`,
	} {
		got, err := lookup(v, path)
		if err != nil {
			t.Errorf("lookup %q: %v", path, err)
			continue
		}
		if !equal(got, mustDecode(t, want)) {
			t.Errorf("lookup %q: %s, want %s", path, show(got), want)
		}
	}
	for _, path := range []string{"nope", "slots[2]", "id.x", "slots[x]", "slots[0"} {
		if _, err := lookup(v, path); err == nil {
			t.Errorf("lookup %q finds something", path)
		}
	}
	arr := mustDecode(t, `[{"uuid": "u"}]`)
	if got, err := lookup(arr, "[0].uuid"); err != nil || got != "u" {
		t.Errorf("lookup [0].uuid: %v %v", got, err)
	}
}
