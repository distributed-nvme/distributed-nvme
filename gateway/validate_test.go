package gateway

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/distributed-nvme/distributed-nvme/common"
	"github.com/distributed-nvme/distributed-nvme/pb"
)

// This file pins gateway.md GW4: every row of architecture.md, Common
// validation, as a table-driven case against the pure validators of
// validate.go. It does no I/O at all: no etcd, no clock, no agent.
//
// Every case asserts the gRPC CODE, never merely "an error came back".
// Violations of Common validation are GW7's INVALID_ARGUMENT and nothing else,
// and a client
// branches on the code: a validator that refused with, say, ABORTED would
// make a malformed request look like a lost race and be retried for ever.

// ---------------------------------------------------------------------------
// Shared assertions
// ---------------------------------------------------------------------------

// validateWantCode asserts the code one validator produced. codes.OK is the
// "accepted" case, because status.Code(nil) is exactly that, so acceptance and
// refusal share one table column and no case can silently stop asserting.
func validateWantCode(
	t *testing.T,
	what string,
	err error,
	want codes.Code,
) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Errorf("%s: code %s (err %v), want %s", what, got, err, want)
	}
}

// validateWantMsg asserts a refusal names what the caller must fix. The
// messages of architecture.md, Common validation, are the only thing a human
// operator sees, so the field name (and, for the pattern row, the pattern
// itself) being in the text is part of the contract.
func validateWantMsg(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: no error, want one mentioning %q", what, want)
		return
	}
	if msg := status.Convert(err).Message(); !strings.Contains(msg, want) {
		t.Errorf("%s: message %q does not mention %q", what, msg, want)
	}
}

// validateNqnOfLen builds a pattern-valid NQN of exactly n bytes, so that the
// MaxNqnLength boundary is pinned on its own: a hand-written long NQN would
// trip the pattern too and the test would pass for the wrong reason.
func validateNqnOfLen(t *testing.T, n int) string {
	t.Helper()
	const head = "nqn.2024-01.io.dnv:"
	if n <= len(head) {
		t.Fatalf("cannot build a valid NQN of %d bytes", n)
	}
	return head + strings.Repeat("a", n-len(head))
}

// ---------------------------------------------------------------------------
// Names: MaxStrSize and ValidStrPattern (architecture.md, Common validation)
// ---------------------------------------------------------------------------

// TestValidateName pins the required-name row of architecture.md, Common
// validation: non-empty, at most
// MaxStrSize BYTES, and drawn from ValidStrPattern. The size limit is counted
// in bytes and not in runes, which is why a 33-character two-byte string is
// refused at 66 bytes.
func TestValidateName(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  codes.Code
	}{
		{"empty", "", codes.InvalidArgument},
		{"single char", "a", codes.OK},
		{"every allowed class", "aZ9-_/.:", codes.OK},
		{"an addr_port", "192.168.0.17:9000", codes.OK},
		{"a path-like location", "/rack/1.a", codes.OK},
		{
			"at MaxStrSize",
			strings.Repeat("a", common.MaxStrSize),
			codes.OK,
		},
		{
			"one byte over MaxStrSize",
			strings.Repeat("a", common.MaxStrSize+1),
			codes.InvalidArgument,
		},
		{
			"64 runes but 128 bytes",
			strings.Repeat("é", common.MaxStrSize),
			codes.InvalidArgument,
		},
		{"space", "a b", codes.InvalidArgument},
		{"at sign", "a@b", codes.InvalidArgument},
		{"bang", "sp!", codes.InvalidArgument},
		{"star", "sp*", codes.InvalidArgument},
		{"comma", "a,b", codes.InvalidArgument},
		{"tab", "a\tb", codes.InvalidArgument},
		{"embedded newline", "a\nb", codes.InvalidArgument},
		{"trailing newline", "abc\n", codes.InvalidArgument},
		{"non ascii", "café", codes.InvalidArgument},
		{"nul byte", "a\x00b", codes.InvalidArgument},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateName",
				validateName("sp_name", item.value), item.want)
		})
	}
}

// TestValidateOptionalName pins the one difference of the optional row: an
// empty cluster_name / location is legal and defaults at use time, while a
// non-empty one obeys the same size and pattern rules.
func TestValidateOptionalName(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  codes.Code
	}{
		{"empty is legal", "", codes.OK},
		{"non-empty is checked", "ok-1", codes.OK},
		{
			"over MaxStrSize",
			strings.Repeat("a", common.MaxStrSize+1),
			codes.InvalidArgument,
		},
		{"bad character", "bad name", codes.InvalidArgument},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateOptionalName",
				validateOptionalName("cluster_name", item.value), item.want)
		})
	}
}

// TestValidateNameMessages pins what a name refusal of architecture.md, Common
// validation, tells the caller: the
// request field it came from, and — for the pattern row — the pattern itself,
// so the message is actionable without the spec at hand.
func TestValidateNameMessages(t *testing.T) {
	validateWantMsg(t, "empty",
		validateName("td_name", ""), "td_name")
	validateWantMsg(t, "too long",
		validateName("td_name", strings.Repeat("a", common.MaxStrSize+1)),
		"td_name")
	validateWantMsg(t, "too long cites the maximum",
		validateName("td_name", strings.Repeat("a", common.MaxStrSize+1)),
		"65")
	validateWantMsg(t, "bad pattern cites the pattern",
		validateName("td_name", "bad name"), common.ValidStrPattern)
}

// TestValidateRepNameAndTheWorkersName pins the reserved prefix of
// CreateRepair's rep_name (architecture.md, Common validation) against the
// sp worker's names. A name common.WorkerRepName builds passes the common
// name rule, pattern and length, so the calls that address a repair by name
// (validateRepairRef) take it at every id and time; and validateRepName
// refuses a name that passes that rule exactly when
// common.HasRepNameReservedPrefix says it carries the prefix, with the
// prefix in its message, so the gateway never creates a repair the worker
// would take for its own.
func TestValidateRepNameAndTheWorkersName(t *testing.T) {
	names := []string{
		common.WorkerRepName(0, 0, 0),
		common.WorkerRepName(^uint64(0), ^uint64(0), ^uint64(0)),
		common.WorkerRepName(0x100, 0x1ab, 1700000000),
		common.RepNameReservedPrefix,
		common.RepNameReservedPrefix + "x",
		"rep-a",
		"_internal__x",
		"__INTERNAL__x",
		"x" + common.RepNameReservedPrefix,
	}
	for i, name := range names {
		what := fmt.Sprintf("name %q", name)
		if i < 3 {
			validateWantCode(t, what+" by the common name rule",
				validateName("rep_name", name), codes.OK)
			validateWantCode(t, what+" by validateRepairRef",
				validateRepairRef("", "pool", name), codes.OK)
		}
		if err := validateName("rep_name", name); err != nil {
			t.Fatalf("%s breaks the common name rule: %v", what, err)
		}
		err := validateRepName(name)
		if common.HasRepNameReservedPrefix(name) {
			validateWantCode(t, what, err, codes.InvalidArgument)
			validateWantMsg(t, what, err, "starts with the reserved prefix "+
				fmt.Sprintf("%q", common.RepNameReservedPrefix))
		} else {
			validateWantCode(t, what, err, codes.OK)
		}
	}
}

// ---------------------------------------------------------------------------
// NQNs (architecture.md, Common validation)
// ---------------------------------------------------------------------------

// TestValidateNqn pins the NQN row: non-empty, at most MaxNqnLength bytes,
// ValidNqnPattern — a date, a lower-case domain, a ':' and a non-empty suffix
// of letters, digits, '.', '_', ':' and '-' — and no "..".
func TestValidateNqn(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  codes.Code
	}{
		{"empty", "", codes.InvalidArgument},
		{"the dnv form", "nqn.2024-01.io.dnv:sp-1", codes.OK},
		{"a host nqn", "nqn.2014-08.org.nvmexpress:uuid:abc", codes.OK},
		{"hyphenated domain", "nqn.2001-04.com.my-corp:x", codes.OK},
		{"month 01", "nqn.2024-01.io.dnv:x", codes.OK},
		{"month 12", "nqn.2024-12.io.dnv:x", codes.OK},
		{"month 00", "nqn.2024-00.io.dnv:x", codes.InvalidArgument},
		{"month 13", "nqn.2024-13.io.dnv:x", codes.InvalidArgument},
		{"single digit month", "nqn.2024-1.io.dnv:x", codes.InvalidArgument},
		{"three digit year", "nqn.202-01.io.dnv:x", codes.InvalidArgument},
		{"no nqn prefix", "iqn.2024-01.io.dnv:x", codes.InvalidArgument},
		{"no colon", "nqn.2024-01.io.dnv", codes.InvalidArgument},
		{"empty after colon", "nqn.2024-01.io.dnv:", codes.InvalidArgument},
		{"underscore in domain", "nqn.2024-01.io_dnv:x", codes.InvalidArgument},
		{"leading space", " nqn.2024-01.io.dnv:x", codes.InvalidArgument},
		{"inner space", "nqn.2024-01.io.example:a b", codes.InvalidArgument},
		{"tab", "nqn.2024-01.io.example:a\tb", codes.InvalidArgument},
		{"slash", "nqn.2024-01.io.example:a/b", codes.InvalidArgument},
		{"dot-dot in the suffix", "nqn.2024-01.io.example:a..b",
			codes.InvalidArgument},
		{"dot-dot in the domain", "nqn.2024-01.io..example:x",
			codes.InvalidArgument},
		{"upper-case domain", "nqn.2024-01.IO.example:x",
			codes.InvalidArgument},
		{"domain opens with a hyphen", "nqn.2024-01.-io.example:x",
			codes.InvalidArgument},
		{"suffix with upper case and punctuation",
			"nqn.2024-01.io.example:Vol_A-1.b:c", codes.OK},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateNqn",
				validateNqn("nqn", item.value), item.want)
		})
	}
}

// TestValidateHostFacingNqn pins the dnv-namespace row of architecture.md,
// Common validation: the refusal is
// IsDnvNqn's prefix, NqnPrefix + ":", and neither "decodes as a dnv kind" —
// which would pass a prefix-only name the cn agent then never sweeps — nor
// the bare prefix, which would refuse the suites' own nqn.2024-01.io.dnv-it:
// subsystems. A name the NQN row refuses stays refused.
func TestValidateHostFacingNqn(t *testing.T) {
	nf := common.NewNameFmt("")
	cases := []struct {
		name  string
		value string
		want  codes.Code
	}{
		{"a leg's", nf.LegNqn(1, 2, 3), codes.InvalidArgument},
		{"a transfer's", nf.XferNqn(1, 2, 3), codes.InvalidArgument},
		{"prefix that decodes to nothing", common.NqnPrefix + ":x",
			codes.InvalidArgument},
		{"no colon after the prefix", "nqn.2024-01.io.dnv-it:x", codes.OK},
		{"another date", "nqn.2025-01.io.dnv:x", codes.OK},
		{"outside the namespace", "nqn.2024-01.io.example:x", codes.OK},
		{"outside the namespace but a slash", "nqn.2024-01.io.example:a/b",
			codes.InvalidArgument},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateHostFacingNqn",
				validateHostFacingNqn("nqn", item.value), item.want)
		})
	}
}

// TestValidateCloneSrcNqn pins the clone source row of architecture.md,
// Common validation: a src_nqn in the dnv namespace is taken only when it
// decodes as a transfer NQN, of this cluster or another; one that decodes
// to nothing, or as any other dnv kind, is refused, since it names no volume
// a clone could copy: a leg's subsystem exports one side of a mirror, the
// other kinds are host NQNs, and one that decodes to nothing names nothing
// dnv makes. A name outside the namespace keeps validateNqn's rule.
func TestValidateCloneSrcNqn(t *testing.T) {
	nf := common.NewNameFmt("")
	cases := []struct {
		name  string
		value string
		want  codes.Code
	}{
		{"a transfer", nf.XferNqn(1, 2, 3), codes.OK},
		{"a transfer of another cluster", nf.XferNqn(9, 2, 3), codes.OK},
		{"a leg's", nf.LegNqn(1, 2, 3), codes.InvalidArgument},
		{"a cntlr's host", nf.CntlrHostNqn(1, 2, 3, 4),
			codes.InvalidArgument},
		{"prefix that decodes to nothing", common.NqnPrefix +
			":legacy-volume", codes.InvalidArgument},
		{"no colon after the prefix", "nqn.2024-01.io.dnv-it:x", codes.OK},
		{"outside the namespace", "nqn.2024-01.io.example:x", codes.OK},
		{"outside the namespace but a comma",
			"nqn.2024-01.io.example:x,hostnqn=y", codes.InvalidArgument},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateCloneSrcNqn",
				validateCloneSrcNqn("src_nqn", item.value), item.want)
		})
	}
}

// TestCreateCloneRefusesADnvSourceThatIsNoTransfer pins the rule at the
// RPC: CreateClone with an src_nqn in the dnv namespace that decodes to
// nothing is INVALID_ARGUMENT, and nothing is written.
func TestCreateCloneRefusesADnvSourceThatIsNoTransfer(t *testing.T) {
	env := newVolEnv(t)
	env.putTd("dst", 900, 0, true)
	req := volCloneRequest(env, "clone-a", "dst")
	req.SrcNqn = common.NqnPrefix + ":legacy-volume"
	_, err := env.srv.CreateClone(env.ctx, req)
	if status.Code(err) != codes.InvalidArgument ||
		!strings.Contains(err.Error(), "is no transfer NQN") {
		t.Fatalf("CreateClone: %v, want INVALID_ARGUMENT naming the rule",
			err)
	}
}

// TestValidateExistingNqn pins the row of architecture.md, Common validation,
// for the nqn of DeleteNamespace and
// DeleteSubsystem: only non-empty and at most MaxNqnLength bytes, so that a
// subsystem stored under a name the NQN row or the dnv-namespace row came to
// refuse can still be emptied and deleted.
func TestValidateExistingNqn(t *testing.T) {
	nf := common.NewNameFmt("")
	cases := []struct {
		name  string
		value string
		want  codes.Code
	}{
		{"empty", "", codes.InvalidArgument},
		{"at MaxNqnLength", strings.Repeat("a", common.MaxNqnLength),
			codes.OK},
		{"one byte over MaxNqnLength",
			strings.Repeat("a", common.MaxNqnLength+1), codes.InvalidArgument},
		{"a legal NQN", "nqn.2024-01.io.example:x", codes.OK},
		{"a leg's dnv NQN", nf.LegNqn(1, 2, 3), codes.OK},
		{"a slash", "nqn.2024-01.io.example:a/b", codes.OK},
		{"a dot-dot", "nqn.2024-01.io.example:a..b", codes.OK},
		{"a space", "nqn.2024-01.io.example:a b", codes.OK},
		{"an upper-case domain", "nqn.2024-01.Com.Example:x", codes.OK},
		{"a plus sign", "nqn.2024-01.io.example:a+b", codes.OK},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateExistingNqn",
				validateExistingNqn("nqn", item.value), item.want)
		})
	}
}

// TestValidateNqnLength pins the MaxNqnLength boundary exactly: 223 bytes is
// the longest NQN NVMe allows and 224 is one too many. The refusal is the size
// row and not the pattern row — both operands are pattern-valid.
func TestValidateNqnLength(t *testing.T) {
	atMax := validateNqnOfLen(t, common.MaxNqnLength)
	overMax := validateNqnOfLen(t, common.MaxNqnLength+1)
	validateWantCode(t, "at MaxNqnLength",
		validateNqn("nqn", atMax), codes.OK)
	validateWantCode(t, "one byte over MaxNqnLength",
		validateNqn("nqn", overMax), codes.InvalidArgument)
	validateWantMsg(t, "one byte over MaxNqnLength",
		validateNqn("nqn", overMax), "224")
}

// TestValidateNqnRejectsDiscoveryNqn pins the sentence of architecture.md,
// Common validation, that saves every
// name-taking RPC a special case: ValidNqnPattern demands a ':' after the
// domain part, and the well-known discovery NQN has none, so it can never
// validate. No dnv object can be named it and CreateSubsystem needs no
// separate rejection — which is exactly why this assertion has to exist here,
// as the only place the impossibility is checked.
func TestValidateNqnRejectsDiscoveryNqn(t *testing.T) {
	err := validateNqn("nqn", common.NvmeDiscoveryNqn)
	validateWantCode(t, "discovery nqn", err, codes.InvalidArgument)
	validateWantMsg(t, "discovery nqn", err, "not a valid NQN")
	// Length is not what refuses it: it is well under MaxNqnLength, so only
	// the missing ':' can be doing the work.
	if len(common.NvmeDiscoveryNqn) > common.MaxNqnLength {
		t.Fatalf("the discovery NQN is %d bytes, so this test would pass "+
			"on the length row instead of the pattern row",
			len(common.NvmeDiscoveryNqn))
	}
	// And appending a ':' suffix turns it into a legal NQN, which pins that
	// the ':' really is the discriminator.
	validateWantCode(t, "discovery nqn plus a suffix",
		validateNqn("nqn", common.NvmeDiscoveryNqn+":x"), codes.OK)
}

// TestValidateHosts pins the allowed_hosts row: at most MaxHostCntPerSs
// entries, each a valid NQN. An absent list is legal — a subsystem with no
// allowed host simply admits nobody.
func TestValidateHosts(t *testing.T) {
	full := make([]string, 0, common.MaxHostCntPerSs+1)
	for idx := 0; idx <= common.MaxHostCntPerSs; idx++ {
		full = append(full, validateNqnOfLen(t, 40+idx))
	}
	cases := []struct {
		name  string
		hosts []string
		want  codes.Code
	}{
		{"nil", nil, codes.OK},
		{"empty", []string{}, codes.OK},
		{"one", full[:1], codes.OK},
		{"at MaxHostCntPerSs", full[:common.MaxHostCntPerSs], codes.OK},
		{"one over MaxHostCntPerSs", full, codes.InvalidArgument},
		{
			"a member that is not an NQN",
			[]string{full[0], "not-an-nqn"},
			codes.InvalidArgument,
		},
		{
			"an empty member",
			[]string{full[0], ""},
			codes.InvalidArgument,
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateHosts",
				validateHosts("allowed_hosts", item.hosts), item.want)
		})
	}
}

// ---------------------------------------------------------------------------
// Bounded numerics and the "zero means unset" rule (architecture.md, Common validation)
// ---------------------------------------------------------------------------

// TestValidateBound pins the rule the whole numeric half of architecture.md,
// Common validation, rests on: on
// the REQUEST side a proto3 zero is "unset" and asks for the Default*, so zero
// is ALWAYS accepted here even when the minimum is 1, and only a non-zero
// value outside [min, max] is refused. Nothing in validate.go rewrites the
// value; the handler substitutes the default afterwards, once, and stores the
// concrete result. The model's stored-conf validators have no such escape
// hatch — a zero there is corruption — which is exactly why this side has to
// keep accepting one.
func TestValidateBound(t *testing.T) {
	cases := []struct {
		name  string
		value uint64
		want  codes.Code
	}{
		{"zero is unset, never refused", 0, codes.OK},
		{"just below min", 9, codes.InvalidArgument},
		{"at min", 10, codes.OK},
		{"inside", 50, codes.OK},
		{"at max", 100, codes.OK},
		{"just above max", 101, codes.InvalidArgument},
		{"far above max", ^uint64(0), codes.InvalidArgument},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateBound",
				validateBound("f", item.value, 10, 100), item.want)
		})
	}
}

// TestValidateDnBinConf pins the dn_bin_conf.extent_size row — a power of
// two in [64 MiB, 1 GiB], zero unset — and the shift ladder of architecture.md, DN bins, which is
// all-or-nothing.
//
// All four shifts zero is the proto3 "unset" that asks for the 0/4/8/12
// default and is accepted; any other set must already BE a ladder
// 0 <= bin0 < bin1 < bin2 < bin3 <= 63. The stored ladder is what every
// capacity key in the cluster is written under for the cluster's whole life
// (architecture.md, Common validation: nothing resolves it again on read), so
// an operator who asks for a
// ladder that is not one has to be told here — quietly substituting the
// default would hand them a cluster binned differently from the one they
// asked for, and there is no UpdateCluster RPC to correct it with.
func TestValidateDnBinConf(t *testing.T) {
	cases := []struct {
		name string
		conf *pb.DnBinConf
		want codes.Code
	}{
		{"nil", nil, codes.OK},
		{"empty", &pb.DnBinConf{}, codes.OK},
		{
			"at MinDnExtSize",
			&pb.DnBinConf{ExtentSize: common.MinDnExtSize},
			codes.OK,
		},
		{
			"below MinDnExtSize",
			&pb.DnBinConf{ExtentSize: common.MinDnExtSize - 1},
			codes.InvalidArgument,
		},
		{
			"at MaxDnExtSize",
			&pb.DnBinConf{ExtentSize: common.MaxDnExtSize},
			codes.OK,
		},
		{
			"above MaxDnExtSize",
			&pb.DnBinConf{ExtentSize: common.MaxDnExtSize + 1},
			codes.InvalidArgument,
		},
		{
			// Inside the bounds and off a power of two.
			"100000000, not a power of two",
			&pb.DnBinConf{ExtentSize: 100000000},
			codes.InvalidArgument,
		},
		{
			"MinDnExtSize + 4096, whole 4 KiB blocks but not a power of two",
			&pb.DnBinConf{ExtentSize: common.MinDnExtSize + 4096},
			codes.InvalidArgument,
		},
		{
			"2 × MinDnExtSize",
			&pb.DnBinConf{ExtentSize: 2 * common.MinDnExtSize},
			codes.OK,
		},
		{
			// The all-zero set the "empty" and "nil" rows above also carry,
			// spelled out beside an explicit ladder so the two arms of the
			// rule sit next to each other: this one asks for the default.
			"the all-zero ladder asks for the default",
			&pb.DnBinConf{
				ExtentSize: common.DefaultDnExtSize,
				Bin0Shift:  0, Bin1Shift: 0, Bin2Shift: 0, Bin3Shift: 0,
			},
			codes.OK,
		},
		{
			"an explicit increasing ladder",
			&pb.DnBinConf{
				Bin0Shift: 1, Bin1Shift: 5, Bin2Shift: 9, Bin3Shift: 63,
			},
			codes.OK,
		},
		{
			// bin0 above bin1 and bin2 below both: not a ladder in any
			// reading, and the stored bins would be nonsense rather than
			// merely unusual.
			"absurd shifts are refused",
			&pb.DnBinConf{
				Bin0Shift: 99, Bin1Shift: 1, Bin2Shift: 0, Bin3Shift: 7,
			},
			codes.InvalidArgument,
		},
		{
			// Increasing, but bin3 past the 63 a uint64 level can be shifted
			// by: the ladder's top rung has to stay expressible.
			"bin3_shift above 63",
			&pb.DnBinConf{
				Bin0Shift: 0, Bin1Shift: 4, Bin2Shift: 8, Bin3Shift: 64,
			},
			codes.InvalidArgument,
		},
		{
			// Three of four set is still "not all zero", so the whole set is
			// held to the ladder and a zero bin3 fails it. There is no
			// shift-by-shift defaulting to fall back on.
			"a partially set ladder",
			&pb.DnBinConf{Bin0Shift: 0, Bin1Shift: 4, Bin2Shift: 8},
			codes.InvalidArgument,
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateDnBinConf",
				validateDnBinConf(item.conf), item.want)
		})
	}
	// The refusal names the field, and both bounds are powers of two, so the
	// bound rows above judge the bounds alone.
	validateWantMsg(t, "validateDnBinConf",
		validateDnBinConf(&pb.DnBinConf{ExtentSize: 100000000}),
		"dn_bin_conf.extent_size 100000000 is not a power of two")
	for _, bound := range []uint64{
		common.MinDnExtSize, common.MaxDnExtSize, common.DefaultDnExtSize,
	} {
		if bound&(bound-1) != 0 {
			t.Errorf("extent size bound or default %d is not a power of "+
				"two", bound)
		}
	}
}

// TestValidateAllocConf pins both batch-size rows: [1, 1024], zero unset, and
// each member checked independently so a good dn_batch_size cannot mask a bad
// cn_batch_size.
func TestValidateAllocConf(t *testing.T) {
	cases := []struct {
		name string
		conf *pb.AllocConf
		want codes.Code
	}{
		{"nil", nil, codes.OK},
		{"both unset", &pb.AllocConf{}, codes.OK},
		{
			"both at min",
			&pb.AllocConf{
				DnBatchSize: common.MinAllocDnBatchSize,
				CnBatchSize: common.MinAllocCnBatchSize,
			},
			codes.OK,
		},
		{
			"both at max",
			&pb.AllocConf{
				DnBatchSize: common.MaxAllocDnBatchSize,
				CnBatchSize: common.MaxAllocCnBatchSize,
			},
			codes.OK,
		},
		{
			"dn above max",
			&pb.AllocConf{DnBatchSize: common.MaxAllocDnBatchSize + 1},
			codes.InvalidArgument,
		},
		{
			"cn above max, dn fine",
			&pb.AllocConf{
				DnBatchSize: 16,
				CnBatchSize: common.MaxAllocCnBatchSize + 1,
			},
			codes.InvalidArgument,
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateAllocConf",
				validateAllocConf(item.conf), item.want)
		})
	}
}

// TestValidateHealthCheckConf pins the four round-interval rows: [1, 3600]
// seconds each, zero unset, each member checked on its own.
func TestValidateHealthCheckConf(t *testing.T) {
	const over = common.MaxHealthCheckInterval + 1
	cases := []struct {
		name string
		conf *pb.HealthCheckConf
		want codes.Code
	}{
		{"nil", nil, codes.OK},
		{"all unset", &pb.HealthCheckConf{}, codes.OK},
		{
			"all at min",
			&pb.HealthCheckConf{
				DnInterval:    common.MinHealthCheckInterval,
				CnInterval:    common.MinHealthCheckInterval,
				SideInterval:  common.MinHealthCheckInterval,
				CntlrInterval: common.MinHealthCheckInterval,
			},
			codes.OK,
		},
		{
			"all at max",
			&pb.HealthCheckConf{
				DnInterval:    common.MaxHealthCheckInterval,
				CnInterval:    common.MaxHealthCheckInterval,
				SideInterval:  common.MaxHealthCheckInterval,
				CntlrInterval: common.MaxHealthCheckInterval,
			},
			codes.OK,
		},
		{
			"dn over max",
			&pb.HealthCheckConf{DnInterval: over},
			codes.InvalidArgument,
		},
		{
			"cn over max",
			&pb.HealthCheckConf{CnInterval: over},
			codes.InvalidArgument,
		},
		{
			"side over max",
			&pb.HealthCheckConf{SideInterval: over},
			codes.InvalidArgument,
		},
		{
			"cntlr over max",
			&pb.HealthCheckConf{CntlrInterval: over},
			codes.InvalidArgument,
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateHealthCheckConf",
				validateHealthCheckConf(item.conf), item.want)
		})
	}
}

// TestValidateHydrateConf pins a clone's hydration knobs (architecture.md,
// Common validation): the batch from MinHydrateBatch to MaxHydrateBatch and
// the pause at most MaxHydratePauseMs, a zero unset in both.
func TestValidateHydrateConf(t *testing.T) {
	cases := []struct {
		name string
		conf *pb.HydrateConf
		want codes.Code
	}{
		{"nil", nil, codes.OK},
		{"both unset", &pb.HydrateConf{}, codes.OK},
		{"both at min", &pb.HydrateConf{Batch: common.MinHydrateBatch,
			PauseMs: 1}, codes.OK},
		{"both at max", &pb.HydrateConf{Batch: common.MaxHydrateBatch,
			PauseMs: common.MaxHydratePauseMs}, codes.OK},
		{"batch over max", &pb.HydrateConf{
			Batch: common.MaxHydrateBatch + 1}, codes.InvalidArgument},
		{"pause over max", &pb.HydrateConf{
			PauseMs: common.MaxHydratePauseMs + 1}, codes.InvalidArgument},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateHydrateConf",
				validateHydrateConf("hydrate_conf", item.conf), item.want)
		})
	}
}

// TestValidateListCountClamp pins the last numeric row of architecture.md,
// Common validation — list `count`, min 1, max MaxListCnt, default
// DefaultListCnt. The resolver lives in common.go's pageLimit rather than
// validate.go because it returns the resolved limit as well as the refusal,
// but it is a Common validation row and this is the table that owns it: 0
// resolves to 64, 1024 is accepted verbatim and 1025 is refused.
func TestValidateListCountClamp(t *testing.T) {
	cases := []struct {
		name  string
		count uint32
		limit int
		want  codes.Code
	}{
		{"zero selects the default", 0, common.DefaultListCnt, codes.OK},
		{"one", 1, 1, codes.OK},
		{"below the default", 10, 10, codes.OK},
		{"at MaxListCnt", common.MaxListCnt, common.MaxListCnt, codes.OK},
		{"one over MaxListCnt", common.MaxListCnt + 1, 0,
			codes.InvalidArgument},
		{"absurd", ^uint32(0), 0, codes.InvalidArgument},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			limit, err := pageLimit(item.count)
			validateWantCode(t, "pageLimit", err, item.want)
			if limit != item.limit {
				t.Errorf("pageLimit(%d) = %d, want %d",
					item.count, limit, item.limit)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Transport configurations
// ---------------------------------------------------------------------------

// TestValidateTrConf pins that all four NvmeTrConf members obey the name row
// of architecture.md, Common validation, whose pattern needs a character, so
// a message with any member set must have all four; that tr_svc_id is held
// to MaxTrSvcIdLength on top of it, the width the discovery log copies it
// into (cdc.md DS3); and that an entirely empty message is accepted here:
// the RPCs that require a non-empty one (CreateDiskNode,
// CreateControllerNode) say so themselves through trConfEmpty.
func TestValidateTrConf(t *testing.T) {
	good := func() *pb.NvmeTrConf {
		return &pb.NvmeTrConf{
			TrType:  "tcp",
			AdrFam:  "ipv4",
			TrAddr:  "192.168.0.17",
			TrSvcId: "4420",
		}
	}
	long := strings.Repeat("a", common.MaxStrSize+1)
	withTrType := good()
	withTrType.TrType = "bad type"
	withAdrFam := good()
	withAdrFam.AdrFam = long
	withTrAddr := good()
	withTrAddr.TrAddr = "192.168.0.17 "
	withTrSvcId := good()
	withTrSvcId.TrSvcId = "44 20"
	svcIdAtWidth := good()
	svcIdAtWidth.TrSvcId = strings.Repeat("9", common.MaxTrSvcIdLength)
	svcIdOverWidth := good()
	svcIdOverWidth.TrSvcId = strings.Repeat("9", common.MaxTrSvcIdLength+1)
	cases := []struct {
		name string
		conf *pb.NvmeTrConf
		want codes.Code
	}{
		{"nil", nil, codes.OK},
		{"empty is accepted here", &pb.NvmeTrConf{}, codes.OK},
		{"complete", good(), codes.OK},
		{"bad tr_type", withTrType, codes.InvalidArgument},
		{"over-long adr_fam", withAdrFam, codes.InvalidArgument},
		{"bad tr_addr", withTrAddr, codes.InvalidArgument},
		{"bad tr_svc_id", withTrSvcId, codes.InvalidArgument},
		{"tr_svc_id at the discovery log width", svcIdAtWidth, codes.OK},
		{"tr_svc_id one byte over it", svcIdOverWidth,
			codes.InvalidArgument},
		{"no tr_type", &pb.NvmeTrConf{AdrFam: "ipv4",
			TrAddr: "192.168.0.17", TrSvcId: "4420"}, codes.InvalidArgument},
		{"no adr_fam", &pb.NvmeTrConf{TrType: "tcp",
			TrAddr: "192.168.0.17", TrSvcId: "4420"}, codes.InvalidArgument},
		{"no tr_addr", &pb.NvmeTrConf{TrType: "tcp", AdrFam: "ipv4",
			TrSvcId: "4420"}, codes.InvalidArgument},
		{"no tr_svc_id", &pb.NvmeTrConf{TrType: "tcp", AdrFam: "ipv4",
			TrAddr: "192.168.0.17"}, codes.InvalidArgument},
	}
	// The two words dnv serves: tr_type tcp in lower case, which the cdc
	// matches exactly, and adr_fam ipv4 or ipv6, the two the cdc renders.
	for _, words := range []struct {
		trType, adrFam string
		want           codes.Code
	}{
		{"tcp", "ipv6", codes.OK},
		{"TCP", "ipv4", codes.InvalidArgument},
		{"rdma", "ipv4", codes.InvalidArgument},
		{"fc", "ipv4", codes.InvalidArgument},
		{"tcp", "IPv4", codes.InvalidArgument},
		{"tcp", "ib", codes.InvalidArgument},
	} {
		conf := good()
		conf.TrType, conf.AdrFam = words.trType, words.adrFam
		cases = append(cases, struct {
			name string
			conf *pb.NvmeTrConf
			want codes.Code
		}{"tr_type " + words.trType + ", adr_fam " + words.adrFam, conf,
			words.want})
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateTrConf",
				validateTrConf("nvme_tr_conf", item.conf), item.want)
		})
	}
	// A wrong word is named with the words dnv takes.
	upper := good()
	upper.TrType = "TCP"
	validateWantMsg(t, "tr_type TCP", validateTrConf("nvme_tr_conf", upper),
		`nvme_tr_conf.tr_type "TCP" is not tcp`)
	family := good()
	family.AdrFam = "IPv4"
	validateWantMsg(t, "adr_fam IPv4",
		validateTrConf("nvme_tr_conf", family),
		`nvme_tr_conf.adr_fam "IPv4" is neither ipv4 nor ipv6`)
	// A blank member is named, so the operator fills the right one.
	for member, conf := range map[string]*pb.NvmeTrConf{
		"tr_type": {AdrFam: "ipv4", TrAddr: "192.168.0.17", TrSvcId: "4420"},
		"adr_fam": {TrType: "tcp", TrAddr: "192.168.0.17", TrSvcId: "4420"},
		"tr_addr": {TrType: "tcp", AdrFam: "ipv4", TrSvcId: "4420"},
		"tr_svc_id": {TrType: "tcp", AdrFam: "ipv4",
			TrAddr: "192.168.0.17"},
	} {
		validateWantMsg(t, "no "+member,
			validateTrConf("nvme_tr_conf", conf),
			"nvme_tr_conf."+member+" must not be empty")
	}
}

// TestValidateTrConfEmpty pins the predicate CreateDiskNode and
// CreateControllerNode refuse on (architecture.md, Disk nodes): a message is
// empty exactly when all four members are, so any single member makes it
// non-empty.
func TestValidateTrConfEmpty(t *testing.T) {
	cases := []struct {
		name string
		conf *pb.NvmeTrConf
		want bool
	}{
		{"nil", nil, true},
		{"empty", &pb.NvmeTrConf{}, true},
		{"tr_type only", &pb.NvmeTrConf{TrType: "tcp"}, false},
		{"adr_fam only", &pb.NvmeTrConf{AdrFam: "ipv4"}, false},
		{"tr_addr only", &pb.NvmeTrConf{TrAddr: "10.0.0.1"}, false},
		{"tr_svc_id only", &pb.NvmeTrConf{TrSvcId: "4420"}, false},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			if got := trConfEmpty(item.conf); got != item.want {
				t.Errorf("trConfEmpty = %v, want %v", got, item.want)
			}
		})
	}
}

// TestValidateTrConfList pins the list form CreateClone and UpdateCloneTrConf
// take: every member of every entry a valid name (architecture.md, Common
// validation), at least one entry, no entry empty, and at most
// MaxCntlrCntPerSp entries, the most cntlrs a source pool has. A clone with
// no source address could never connect, so an empty list is refused and not
// defaulted: CreateClone answers an empty src_tr_conf INVALID_ARGUMENT
// (architecture.md, Clones), and UpdateCloneTrConf shares the check. A longer
// list is refused INVALID_ARGUMENT, the message naming the field and the
// bound, because every cntlr syncup of the destination pool carries it.
func TestValidateTrConfList(t *testing.T) {
	good := &pb.NvmeTrConf{
		TrType:  "tcp",
		AdrFam:  "ipv4",
		TrAddr:  "192.168.0.17",
		TrSvcId: "4420",
	}
	full := make([]*pb.NvmeTrConf, 0, common.MaxCntlrCntPerSp+1)
	for idx := 0; idx <= common.MaxCntlrCntPerSp; idx++ {
		full = append(full, &pb.NvmeTrConf{
			TrType:  "tcp",
			AdrFam:  "ipv4",
			TrAddr:  fmt.Sprintf("192.168.0.%d", 17+idx),
			TrSvcId: "4420",
		})
	}
	cases := []struct {
		name string
		list []*pb.NvmeTrConf
		want codes.Code
	}{
		{"nil", nil, codes.InvalidArgument},
		{"empty", []*pb.NvmeTrConf{}, codes.InvalidArgument},
		{"one entry", []*pb.NvmeTrConf{good}, codes.OK},
		{"two entries", []*pb.NvmeTrConf{good, good}, codes.OK},
		{
			"at MaxCntlrCntPerSp",
			full[:common.MaxCntlrCntPerSp],
			codes.OK,
		},
		{"one over MaxCntlrCntPerSp", full, codes.InvalidArgument},
		{
			"an empty entry",
			[]*pb.NvmeTrConf{good, {}},
			codes.InvalidArgument,
		},
		{
			"a nil entry",
			[]*pb.NvmeTrConf{good, nil},
			codes.InvalidArgument,
		},
		{
			"an entry with a bad member",
			[]*pb.NvmeTrConf{good, {TrType: "tcp", AdrFam: "ipv4",
				TrAddr: "10.0.0.1 ", TrSvcId: "4420"}},
			codes.InvalidArgument,
		},
		{
			"an entry with an empty member",
			[]*pb.NvmeTrConf{good, {TrType: "tcp", AdrFam: "ipv4",
				TrSvcId: "4420"}},
			codes.InvalidArgument,
		},
		{
			"an entry of another transport",
			[]*pb.NvmeTrConf{good, {TrType: "rdma", AdrFam: "ipv4",
				TrAddr: "10.0.0.1", TrSvcId: "4420"}},
			codes.InvalidArgument,
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateTrConfList",
				validateTrConfList("src_tr_conf", item.list), item.want)
		})
	}
	err := validateTrConfList("src_tr_conf", full)
	validateWantMsg(t, "one over MaxCntlrCntPerSp", err, "src_tr_conf")
	validateWantMsg(t, "one over MaxCntlrCntPerSp", err,
		fmt.Sprintf("the maximum is %d", common.MaxCntlrCntPerSp))
}

// ---------------------------------------------------------------------------
// BdevConf: bounds, the four geometry rules and the two structural rules
// ---------------------------------------------------------------------------

// TestValidateBdevConf pins every bounded member of a BdevConf
// (architecture.md, Common validation): the store cluster a power of two from
// MinStoreClusterSize to MaxStoreClusterSize, md_ratio and max_data_groups
// in their ranges, the stripe unit a power of two from MinStripeUnit to
// MaxStripeUnit, the mirror's leg count from MinLegCntPerGrp to
// MaxLegCntPerGrp and its region a power of two at most
// MaxMirrorRegionSize. A zero member is the proto3 "unset" and takes part in
// no rule.
//
// low_water_mark_pct is the row with no upper bound: 0 selects
// DefaultPoolLowWatermarkPct and a value above 100 is ACCEPTED and switches
// the auto-grow of architecture.md, Automatic reactions, off, so neither may be
// refused here.
func TestValidateBdevConf(t *testing.T) {
	const kib = uint64(1024)
	const mib = 1024 * kib
	store := func(cluster uint64, mdRatio, maxGrps uint32) *pb.BdevConf {
		return &pb.BdevConf{StoreConf: &pb.StoreConf{
			ClusterSize: cluster, MdRatio: mdRatio, MaxDataGroups: maxGrps,
		}}
	}
	mirror := func(legs uint32, region uint64) *pb.BdevConf {
		return &pb.BdevConf{RedundConf: &pb.RedundConf{
			RedundKind: &pb.RedundConf_RedundMirror{
				RedundMirror: &pb.RedundMirror{LegCnt: legs,
					RegionSize: region},
			},
		}}
	}
	unit := func(unit uint64) *pb.BdevConf {
		return &pb.BdevConf{StripeConf: &pb.StripeConf{Unit: unit}}
	}
	cases := []struct {
		name  string
		conf  *pb.BdevConf
		want  codes.Code
		field string
	}{
		{"nil", nil, codes.OK, ""},
		{"empty", &pb.BdevConf{}, codes.OK, ""},
		{"cluster_size at min", store(common.MinStoreClusterSize, 0, 0),
			codes.OK, ""},
		{"cluster_size below min", store(common.MinStoreClusterSize/2, 0, 0),
			codes.InvalidArgument, "cluster_size"},
		{"cluster_size not a power of two", store(3*mib, 0, 0),
			codes.InvalidArgument, "cluster_size"},
		{"cluster_size at max", store(common.MaxStoreClusterSize, 0, 0),
			codes.OK, ""},
		{"cluster_size over max", store(2*common.MaxStoreClusterSize, 0, 0),
			codes.InvalidArgument, "cluster_size"},
		{"md_ratio at min", store(0, common.MinMdRatio, 0), codes.OK, ""},
		{"md_ratio at max", store(0, common.MaxMdRatio, 0), codes.OK, ""},
		{"md_ratio over max", store(0, common.MaxMdRatio+1, 0),
			codes.InvalidArgument, "md_ratio"},
		{"max_data_groups at min", store(0, 0, common.MinMaxDataGroups),
			codes.OK, ""},
		{"max_data_groups at max", store(0, 0, common.MaxMaxDataGroups),
			codes.OK, ""},
		{"max_data_groups over max", store(0, 0, common.MaxMaxDataGroups+1),
			codes.InvalidArgument, "max_data_groups"},
		{"low_water_mark_pct 100", &pb.BdevConf{StoreConf: &pb.StoreConf{
			LowWaterMarkPct: 100}}, codes.OK, ""},
		{"low_water_mark_pct above 100 switches auto-grow off",
			&pb.BdevConf{StoreConf: &pb.StoreConf{LowWaterMarkPct: 4096}},
			codes.OK, ""},
		{"stripe unit at min", unit(common.MinStripeUnit), codes.OK, ""},
		{"stripe unit below min", unit(common.MinStripeUnit / 2),
			codes.InvalidArgument, "unit"},
		{"stripe unit 12 KiB, not a power of two", unit(12 * kib),
			codes.InvalidArgument, "unit"},
		{"stripe unit at max", unit(common.MaxStripeUnit), codes.OK, ""},
		{"stripe unit over max", unit(2 * common.MaxStripeUnit),
			codes.InvalidArgument, "unit"},
		{"one leg", mirror(common.MinLegCntPerGrp, 0), codes.OK, ""},
		{"the most legs", mirror(common.MaxLegCntPerGrp, 0), codes.OK, ""},
		{"a leg more than a mirror holds",
			mirror(common.MaxLegCntPerGrp+1, 0), codes.InvalidArgument,
			"leg_cnt"},
		{"region at max", mirror(0, common.MaxMirrorRegionSize), codes.OK,
			""},
		{"region over max", mirror(0, 2*common.MaxMirrorRegionSize),
			codes.InvalidArgument, "region_size"},
		{"region not a power of two", mirror(0, 3*mib),
			codes.InvalidArgument, "region_size"},
		{"an unset redund oneof", &pb.BdevConf{RedundConf: &pb.RedundConf{}},
			codes.OK, ""},
		{"any fill rate", &pb.BdevConf{FillRateMibS: 1 << 20}, codes.OK, ""},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			err := validateBdevConf(item.conf)
			validateWantCode(t, "validateBdevConf", err, item.want)
			if item.field != "" {
				validateWantMsg(t, "validateBdevConf", err, item.field)
			}
		})
	}
}

// TestBdevConfCrossRules pins the two rules of architecture.md, Common
// validation, a BdevConf obeys between its members: the store cluster lies
// below the mirror's region, so that a cluster lies within one region; and
// the four lease timers keep the timer rule (common.TimerProblems). A rule
// between members is judged only when the request states all of them; what
// an unset member turns into is judged where the stored conf is built:
// CreateCluster resolves it against the defaults (the "as stored" rows
// below), and CreateStoragePool judges its merge of the request over the
// cluster's conf (TestCreateStoragePoolJudgesTheMergedConf).
func TestBdevConfCrossRules(t *testing.T) {
	const mib = uint64(1024 * 1024)
	both := func(cluster, region uint64) *pb.BdevConf {
		return &pb.BdevConf{
			StoreConf: &pb.StoreConf{ClusterSize: cluster},
			RedundConf: &pb.RedundConf{
				RedundKind: &pb.RedundConf_RedundMirror{
					RedundMirror: &pb.RedundMirror{RegionSize: region},
				},
			},
		}
	}
	lease := func(l, d, m, h uint32) *pb.BdevConf {
		return &pb.BdevConf{LeaseConf: &pb.LeaseConf{
			LeaseMs: l, DeadlineMs: d, MarginMs: m, HoldMs: h}}
	}
	cases := []struct {
		name string
		conf *pb.BdevConf
		want codes.Code
		msg  string
	}{
		{"a cluster below its region", both(4*mib, 8*mib), codes.OK, ""},
		{"a cluster as large as its region", both(8*mib, 8*mib),
			codes.InvalidArgument, "is not below"},
		{"a cluster above its region", both(16*mib, 8*mib),
			codes.InvalidArgument, "is not below"},
		{"the default timers", lease(common.DefaultLeaseMs,
			common.DefaultDeadlineMs, common.DefaultMarginMs,
			common.DefaultHoldMs), codes.OK, ""},
		{"a deadline the lease does not cover", lease(4000, 3000, 3000,
			10000), codes.InvalidArgument, "breaks the timer rule"},
		{"a margin below a lease poll and the floor", lease(16000, 1000,
			1000, 10000), codes.InvalidArgument, "breaks the timer rule"},
		{"a lease and hold past a host's IO timeout", lease(16000, 2000,
			3000, 19000), codes.InvalidArgument, "breaks the timer rule"},
		// The ends of each timer (common.TimerProblems): a lease below
		// MinLeaseMs and a margin above MaxMarginMs, each with every
		// relation kept.
		{"a lease at its floor", lease(common.MinLeaseMs,
			common.MinDeadlineMs, 1000, 10000), codes.OK, ""},
		{"a lease below its floor", lease(common.MinLeaseMs-1,
			common.MinDeadlineMs, 1000, 10000), codes.InvalidArgument,
			"breaks the timer rule: the lease 999 ms is outside"},
		{"a margin at its ceiling", lease(4000, 2000, common.MaxMarginMs,
			10000), codes.OK, ""},
		{"a margin above its ceiling", lease(4000, 2000,
			common.MaxMarginMs+1, 10000), codes.InvalidArgument,
			"breaks the timer rule: the margin 60001 ms is above"},
		{"timers stated in part are not judged", lease(4000, 3000, 0, 0),
			codes.OK, ""},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			err := validateBdevConf(item.conf)
			validateWantCode(t, "validateBdevConf", err, item.want)
			if item.msg != "" {
				validateWantMsg(t, "validateBdevConf", err, item.msg)
			}
		})
	}
	// CreateCluster stores its request resolved against the defaults, so it
	// judges the rules on that message as well: each request below is legal
	// as sent and illegal as stored, and the refusal says it concerns the
	// defaults, because the value it names is one the request never sent.
	const resolvedPrefix = "bdev_conf with its defaults filled in: "
	for _, item := range []struct {
		name string
		conf *pb.BdevConf
		frag string
	}{
		{"a cluster as large as the default region",
			&pb.BdevConf{StoreConf: &pb.StoreConf{
				ClusterSize: common.DefaultMirrorRegionSize}},
			"cluster_size"},
		{"a lease the default deadline breaks",
			&pb.BdevConf{LeaseConf: &pb.LeaseConf{LeaseMs: 2000}},
			"breaks the timer rule"},
	} {
		t.Run("as stored: "+item.name, func(t *testing.T) {
			validateWantCode(t, "validateBdevConf",
				validateBdevConf(item.conf), codes.OK)
			err := validateClusterConfInput(
				&pb.CreateClusterRequest{BdevConf: item.conf})
			validateWantCode(t, "validateClusterConfInput", err,
				codes.InvalidArgument)
			msg := status.Convert(err).Message()
			if !strings.HasPrefix(msg, resolvedPrefix) {
				t.Errorf("message %q does not say it concerns the defaults",
					msg)
			}
			validateWantMsg(t, "validateClusterConfInput", err, item.frag)
		})
	}
	t.Run("as sent: a cluster above the bound", func(t *testing.T) {
		err := validateClusterConfInput(&pb.CreateClusterRequest{
			BdevConf: &pb.BdevConf{StoreConf: &pb.StoreConf{
				ClusterSize: 2 * common.MaxStoreClusterSize}},
		})
		validateWantCode(t, "validateClusterConfInput", err,
			codes.InvalidArgument)
		if msg := status.Convert(err).Message(); strings.HasPrefix(
			msg, resolvedPrefix) {
			t.Errorf("message %q blames the defaults for a value the "+
				"request sent", msg)
		}
	})
}

// ---------------------------------------------------------------------------
// EventThreshold: its one cross-field rule (architecture.md, Common validation)
// ---------------------------------------------------------------------------

// TestValidateEventThreshold pins the leg_unhealthy > side_unhealthy rule, and
// pins that it is applied AFTER default resolution — that is the whole point
// of the row. The leg repair of dnv-worker.md AR8 fires on
// the side threshold when the DN looks dead and on the leg threshold when only
// the cntlr's path is bad, so the leg wait is the longer one by construction.
//
// The cases that leave one member unset are the ones that matter: a request
// naming only side_unhealthy = 1200 is refused because leg_unhealthy resolves
// to DefaultLegUnhealthy = 1200 and 1200 is not greater than 1200. A validator
// that compared the raw fields would accept it (0 vs 1200 reads as "unset,
// nothing to compare") and the SP would be stored with an inverted ladder.
func TestValidateEventThreshold(t *testing.T) {
	cases := []struct {
		name      string
		threshold *pb.EventThreshold
		want      codes.Code
	}{
		{"nil resolves to 1200 > 600", nil, codes.OK},
		{"empty resolves to 1200 > 600", &pb.EventThreshold{}, codes.OK},
		{
			"both stated, leg greater",
			&pb.EventThreshold{SideUnhealthy: 600, LegUnhealthy: 601},
			codes.OK,
		},
		{
			"both stated, equal",
			&pb.EventThreshold{SideUnhealthy: 100, LegUnhealthy: 100},
			codes.InvalidArgument,
		},
		{
			"both stated, leg smaller",
			&pb.EventThreshold{SideUnhealthy: 100, LegUnhealthy: 99},
			codes.InvalidArgument,
		},
		{
			"leg unset, side at the leg default",
			&pb.EventThreshold{SideUnhealthy: common.DefaultLegUnhealthy},
			codes.InvalidArgument,
		},
		{
			"leg unset, side above the leg default",
			&pb.EventThreshold{SideUnhealthy: common.DefaultLegUnhealthy + 1},
			codes.InvalidArgument,
		},
		{
			"leg unset, side just below the leg default",
			&pb.EventThreshold{SideUnhealthy: common.DefaultLegUnhealthy - 1},
			codes.OK,
		},
		{
			"side unset, leg below the side default",
			&pb.EventThreshold{LegUnhealthy: common.DefaultSideUnhealthy - 1},
			codes.InvalidArgument,
		},
		{
			"side unset, leg at the side default",
			&pb.EventThreshold{LegUnhealthy: common.DefaultSideUnhealthy},
			codes.InvalidArgument,
		},
		{
			"side unset, leg above the side default",
			&pb.EventThreshold{LegUnhealthy: common.DefaultSideUnhealthy + 1},
			codes.OK,
		},
		{
			"the other two members never take part",
			&pb.EventThreshold{
				PrimaryUnhealthy: 100000,
				CntlrUnhealthy:   1,
				SideUnhealthy:    10,
				LegUnhealthy:     11,
			},
			codes.OK,
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateEventThreshold",
				validateEventThreshold(item.threshold), item.want)
		})
	}
}

// TestValidateEventThresholdMessageIsResolved pins that the refusal quotes the
// RESOLVED numbers. A message echoing the request's zeros would tell an
// operator "leg_unhealthy 0 must exceed side_unhealthy 1200", which reads as a
// contradiction and hides which default did the work.
func TestValidateEventThresholdMessageIsResolved(t *testing.T) {
	err := validateEventThreshold(
		&pb.EventThreshold{SideUnhealthy: common.DefaultLegUnhealthy})
	validateWantCode(t, "leg unset, side at the leg default",
		err, codes.InvalidArgument)
	validateWantMsg(t, "resolved leg_unhealthy", err, "1200")
}

// TestValidatePrimaryThreshold pins the one threshold rule of architecture.md,
// Common validation, that reads the cluster: a pool's primary_unhealthy, after
// its default is resolved, must be at least twice the cluster's
// health_check_conf.cntlr_interval, so that the err_epoch one missed check
// round stamps, which the next round clears, has a second interval of margin
// before the failover of dnv-worker.md AR5 can fire on it, which also needs
// two unhealthy verdicts in a row from the primary's rounds (dnv-worker.md
// AR10).
//
// As for the leg-over-side rule above, the unset rows are the ones that matter.
// At the default interval an unset primary_unhealthy is accepted: that is every
// pool that a request naming no threshold creates in a cluster created with no
// interval. That row fails when a change to either constant puts
// DefaultPrimaryUnhealthy under twice DefaultHealthCheckInterval. At
// overDefault the same unset member is refused, because its default is under
// that interval's bound: a validator that skipped an unset member would accept
// it, and one that compared the raw zero would refuse the default row instead.
func TestValidatePrimaryThreshold(t *testing.T) {
	// overDefault is the smallest cntlr_interval whose two rounds exceed
	// DefaultPrimaryUnhealthy.
	const overDefault = common.DefaultPrimaryUnhealthy/2 + 1
	// interval is a cluster's health_check_conf with the other three
	// intervals at their default, as CreateCluster stores them.
	interval := func(cntlr uint32) *pb.HealthCheckConf {
		return &pb.HealthCheckConf{
			DnInterval:    common.DefaultHealthCheckInterval,
			CnInterval:    common.DefaultHealthCheckInterval,
			SideInterval:  common.DefaultHealthCheckInterval,
			CntlrInterval: cntlr,
		}
	}
	cases := []struct {
		name      string
		threshold *pb.EventThreshold
		hc        *pb.HealthCheckConf
		want      codes.Code
	}{
		{
			"nil at the default interval",
			nil, interval(common.DefaultHealthCheckInterval), codes.OK,
		},
		{
			"primary unset at the default interval",
			&pb.EventThreshold{SideUnhealthy: 3, LegUnhealthy: 9},
			interval(common.DefaultHealthCheckInterval), codes.OK,
		},
		{
			"nil at an interval whose two rounds exceed the default",
			nil, interval(overDefault), codes.InvalidArgument,
		},
		{
			"primary unset at an interval whose two rounds exceed the default",
			&pb.EventThreshold{CntlrUnhealthy: 600},
			interval(overDefault), codes.InvalidArgument,
		},
		{
			"primary stated at twice the interval",
			&pb.EventThreshold{PrimaryUnhealthy: 14}, interval(7), codes.OK,
		},
		{
			"primary stated one under twice the interval",
			&pb.EventThreshold{PrimaryUnhealthy: 13}, interval(7),
			codes.InvalidArgument,
		},
		{
			"the smallest interval, primary at twice it",
			&pb.EventThreshold{
				PrimaryUnhealthy: 2 * common.MinHealthCheckInterval,
			},
			interval(common.MinHealthCheckInterval), codes.OK,
		},
		{
			"the smallest interval, primary one under twice it",
			&pb.EventThreshold{
				PrimaryUnhealthy: 2*common.MinHealthCheckInterval - 1,
			},
			interval(common.MinHealthCheckInterval), codes.InvalidArgument,
		},
		{
			"the largest interval, primary at twice it",
			&pb.EventThreshold{
				PrimaryUnhealthy: 2 * common.MaxHealthCheckInterval,
			},
			interval(common.MaxHealthCheckInterval), codes.OK,
		},
		{
			"the largest interval, primary one under twice it",
			&pb.EventThreshold{
				PrimaryUnhealthy: 2*common.MaxHealthCheckInterval - 1,
			},
			interval(common.MaxHealthCheckInterval), codes.InvalidArgument,
		},
		{
			"only cntlr_interval counts: the other three at the maximum",
			&pb.EventThreshold{PrimaryUnhealthy: 2},
			&pb.HealthCheckConf{
				DnInterval:    common.MaxHealthCheckInterval,
				CnInterval:    common.MaxHealthCheckInterval,
				SideInterval:  common.MaxHealthCheckInterval,
				CntlrInterval: 1,
			},
			codes.OK,
		},
		{
			"only cntlr_interval counts: the other three at the minimum",
			&pb.EventThreshold{PrimaryUnhealthy: 5},
			&pb.HealthCheckConf{
				DnInterval:    common.MinHealthCheckInterval,
				CnInterval:    common.MinHealthCheckInterval,
				SideInterval:  common.MinHealthCheckInterval,
				CntlrInterval: 3,
			},
			codes.InvalidArgument,
		},
		{
			"the other three thresholds never take part",
			&pb.EventThreshold{
				PrimaryUnhealthy: 4,
				CntlrUnhealthy:   1,
				SideUnhealthy:    1,
				LegUnhealthy:     100000,
			},
			interval(2), codes.OK,
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validatePrimaryThreshold",
				validatePrimaryThreshold(item.threshold, item.hc), item.want)
		})
	}
}

// TestValidatePrimaryThresholdMessageIsResolved pins that the refusal quotes
// the RESOLVED primary_unhealthy, the bound it misses and the interval the
// bound comes from. A message echoing the request's zero would tell an
// operator "primary_unhealthy 0 must be at least 6", which hides that the
// default did the work, and a message without the interval would not say that
// the cluster, which the request cannot change, sets the bound.
func TestValidatePrimaryThresholdMessageIsResolved(t *testing.T) {
	err := validatePrimaryThreshold(
		&pb.EventThreshold{}, &pb.HealthCheckConf{CntlrInterval: 3})
	validateWantCode(t, "primary unset at interval 3",
		err, codes.InvalidArgument)
	validateWantMsg(t, "resolved primary_unhealthy", err,
		"event_threshold.primary_unhealthy 4 ")
	validateWantMsg(t, "the bound", err, "at least 6")
	validateWantMsg(t, "the cluster's interval", err,
		"health_check_conf.cntlr_interval 3")
}

// ---------------------------------------------------------------------------
// CreateCluster's write-once conf (architecture.md, Clusters)
// ---------------------------------------------------------------------------

// TestValidateClusterConfInput pins that CreateCluster's single validation
// point really reaches every member it stores. ClusterConf is write-once, so a
// member this function forgets can never be corrected: a bad value would sit
// in etcd for the life of the cluster and be inherited by every SP created
// under it.
func TestValidateClusterConfInput(t *testing.T) {
	cases := []struct {
		name string
		req  *pb.CreateClusterRequest
		want codes.Code
	}{
		{"nil", nil, codes.OK},
		{"empty takes every default", &pb.CreateClusterRequest{}, codes.OK},
		{
			"named",
			&pb.CreateClusterRequest{ClusterName: "cluster-1"},
			codes.OK,
		},
		{
			"bad cluster_name",
			&pb.CreateClusterRequest{ClusterName: "cluster 1"},
			codes.InvalidArgument,
		},
		{
			"bad bdev_conf",
			&pb.CreateClusterRequest{BdevConf: &pb.BdevConf{
				StripeConf: &pb.StripeConf{Unit: 1},
			}},
			codes.InvalidArgument,
		},
		{
			"bad dn_bin_conf",
			&pb.CreateClusterRequest{
				DnBinConf: &pb.DnBinConf{ExtentSize: 1},
			},
			codes.InvalidArgument,
		},
		{
			"bad alloc_conf",
			&pb.CreateClusterRequest{
				AllocConf: &pb.AllocConf{
					CnBatchSize: common.MaxAllocCnBatchSize + 1,
				},
			},
			codes.InvalidArgument,
		},
		{
			"bad health_check_conf",
			&pb.CreateClusterRequest{
				HealthCheckConf: &pb.HealthCheckConf{
					CntlrInterval: common.MaxHealthCheckInterval + 1,
				},
			},
			codes.InvalidArgument,
		},
		{
			"an all-zero qos_ratio",
			&pb.CreateClusterRequest{QosRatio: &pb.QosRatio{}},
			codes.OK,
		},
		{
			"qos_ratio.strict alone",
			&pb.CreateClusterRequest{QosRatio: &pb.QosRatio{Strict: true}},
			codes.InvalidArgument,
		},
		{
			"qos_ratio.bytes_per_iops alone",
			&pb.CreateClusterRequest{
				QosRatio: &pb.QosRatio{BytesPerIops: 4096},
			},
			codes.InvalidArgument,
		},
		{
			"qos_ratio.bytes_per_bps alone",
			&pb.CreateClusterRequest{
				QosRatio: &pb.QosRatio{BytesPerBps: 4096},
			},
			codes.InvalidArgument,
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateClusterConfInput",
				validateClusterConfInput(item.req), item.want)
		})
	}
}

// TestValidateQosRatio pins the QoS rule of architecture.md, Common
// validation: a ratio that is not all zero is refused, one member at a time,
// because nothing enforces QoS (architecture.md, Controller node, common) and
// a stored non-zero ratio would only mislead; an absent ratio and an all-zero
// one pass. Each refusal names its field, and a value of one is the smallest
// non-zero one, so a check that let a small value through fails here.
func TestValidateQosRatio(t *testing.T) {
	cases := []struct {
		name  string
		ratio *pb.QosRatio
		field string
	}{
		{"absent", nil, ""},
		{"all zero", &pb.QosRatio{}, ""},
		{"strict", &pb.QosRatio{Strict: true}, "qos_ratio.strict"},
		{
			"bytes_per_iops one",
			&pb.QosRatio{BytesPerIops: 1}, "qos_ratio.bytes_per_iops",
		},
		{
			"bytes_per_iops at the maximum",
			&pb.QosRatio{BytesPerIops: ^uint64(0)}, "qos_ratio.bytes_per_iops",
		},
		{
			"bytes_per_bps one",
			&pb.QosRatio{BytesPerBps: 1}, "qos_ratio.bytes_per_bps",
		},
		{
			"bytes_per_bps at the maximum",
			&pb.QosRatio{BytesPerBps: ^uint64(0)}, "qos_ratio.bytes_per_bps",
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			err := validateQosRatio(item.ratio)
			if item.field == "" {
				validateWantCode(t, "validateQosRatio", err, codes.OK)
				return
			}
			validateWantCode(t, "validateQosRatio", err, codes.InvalidArgument)
			validateWantMsg(t, "validateQosRatio", err, item.field)
		})
	}
}

// ---------------------------------------------------------------------------
// cntlid slots (architecture.md, Storage pools and cntlid slots)
// ---------------------------------------------------------------------------

// TestValidateCntlidSlotList pins the slot-list rules: every value below
// CntlidSlotCnt and no duplicates, because architecture.md, cntlid slots,
// gives the cntlrs of one SP distinct slots and a repeated entry would silently
// shrink the usable list.
//
// allowEmpty is the one difference between the two callers:
// CreateStoragePool defaults an empty list to [0..7], while
// UpdateStoragePoolCntlidSlotList refuses one — an SP with no slots can
// place no cntlr.
func TestValidateCntlidSlotList(t *testing.T) {
	all := make([]uint32, 0, common.CntlidSlotCnt)
	for slot := uint32(0); slot < common.CntlidSlotCnt; slot++ {
		all = append(all, slot)
	}
	cases := []struct {
		name       string
		slots      []uint32
		allowEmpty bool
		want       codes.Code
	}{
		{"nil, empty allowed", nil, true, codes.OK},
		{"empty, empty allowed", []uint32{}, true, codes.OK},
		{"nil, empty refused", nil, false, codes.InvalidArgument},
		{"empty, empty refused", []uint32{}, false, codes.InvalidArgument},
		{"slot 0 alone", []uint32{0}, false, codes.OK},
		{"the whole range", all, false, codes.OK},
		{"out of order", []uint32{5, 1, 7, 0}, false, codes.OK},
		{
			"at CnCntlidSlotCnt",
			[]uint32{common.CntlidSlotCnt},
			false,
			codes.InvalidArgument,
		},
		{
			"far above CnCntlidSlotCnt",
			[]uint32{0, 1000},
			false,
			codes.InvalidArgument,
		},
		{"a duplicate", []uint32{0, 1, 0}, false, codes.InvalidArgument},
		{
			"a duplicate is refused even when empty is allowed",
			[]uint32{3, 3},
			true,
			codes.InvalidArgument,
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateCntlidSlotList",
				validateCntlidSlotList(item.slots, item.allowEmpty),
				item.want)
		})
	}
}

// ---------------------------------------------------------------------------
// Enums (GW7's "bad enum" row)
// ---------------------------------------------------------------------------

// TestValidateSpLevel pins that only a declared SpLevel is accepted. The
// levels are spaced 16 apart on purpose, so an undeclared number between two
// of them must be refused rather than rounded to a neighbour: a stored
// SP_LEVEL of 40 would make every comparison of architecture.md, SpLevel,
// ambiguous.
func TestValidateSpLevel(t *testing.T) {
	declared := []pb.SpLevel{
		pb.SpLevel_SP_LEVEL_READWRITE,
		pb.SpLevel_SP_LEVEL_READONLY,
		pb.SpLevel_SP_LEVEL_NO_CLONE,
		pb.SpLevel_SP_LEVEL_NO_STORE,
		pb.SpLevel_SP_LEVEL_NO_MIRROR,
		pb.SpLevel_SP_LEVEL_NO_MIGRATION,
		pb.SpLevel_SP_LEVEL_NO_SIDE,
		pb.SpLevel_SP_LEVEL_DISABLE,
	}
	for _, level := range declared {
		t.Run("declared "+level.String(), func(t *testing.T) {
			validateWantCode(t, "validateSpLevel",
				validateSpLevel(level), codes.OK)
		})
	}
	undeclared := []int32{1, 15, 17, 40, 113, 255, -1, 1 << 20}
	for _, value := range undeclared {
		t.Run("undeclared", func(t *testing.T) {
			validateWantCode(t, "validateSpLevel",
				validateSpLevel(pb.SpLevel(value)), codes.InvalidArgument)
		})
	}
}

// ---------------------------------------------------------------------------
// Node selectors
// ---------------------------------------------------------------------------

// TestValidateNodeSelector pins that both address lists of a NodeSelector go
// through the REQUIRED name rule: an entry is an addr_port and an empty one
// names no node at all, so it is refused rather than skipped.
func TestValidateNodeSelector(t *testing.T) {
	cases := []struct {
		name     string
		selector *pb.NodeSelector
		want     codes.Code
	}{
		{"nil", nil, codes.OK},
		{"empty", &pb.NodeSelector{}, codes.OK},
		{
			"both lists populated",
			&pb.NodeSelector{
				BlackList: []string{"10.0.0.1:9000", "10.0.0.2:9000"},
				WhiteList: []string{"10.0.0.3:9000"},
			},
			codes.OK,
		},
		{
			"an empty black_list entry",
			&pb.NodeSelector{BlackList: []string{""}},
			codes.InvalidArgument,
		},
		{
			"a black_list entry with a bad character",
			&pb.NodeSelector{BlackList: []string{"10.0.0.1 :9000"}},
			codes.InvalidArgument,
		},
		{
			"an over-long white_list entry",
			&pb.NodeSelector{
				WhiteList: []string{strings.Repeat("a", common.MaxStrSize+1)},
			},
			codes.InvalidArgument,
		},
		{
			"a good black_list does not excuse a bad white_list",
			&pb.NodeSelector{
				BlackList: []string{"10.0.0.1:9000"},
				WhiteList: []string{"bad entry"},
			},
			codes.InvalidArgument,
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateNodeSelector",
				validateNodeSelector("dn_selector", item.selector), item.want)
		})
	}
}

// ---------------------------------------------------------------------------
// Namespace identity (architecture.md, Subsystems, namespaces)
// ---------------------------------------------------------------------------

// TestValidateDevIdentity pins the two identity shapes CreateNamespace accepts
// from a caller: the canonical dashed RFC 4122 uuid it would otherwise
// generate, and an NGUID as 16 bytes of hex. Either being empty means "you
// generate it", so the empty string is never a violation — but a supplied
// value the host would parse differently is, because the identity is what a
// multipath host uses to decide two paths are one namespace.
func TestValidateDevIdentity(t *testing.T) {
	const goodUuid = "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
	const goodNguid = "0123456789abcdef0123456789ABCDEF"
	cases := []struct {
		name  string
		uuid  string
		nguid string
		want  codes.Code
	}{
		{"both empty, both generated", "", "", codes.OK},
		{"both supplied", goodUuid, goodNguid, codes.OK},
		{"uuid only", goodUuid, "", codes.OK},
		{"nguid only", "", goodNguid, codes.OK},
		{"upper-case uuid", strings.ToUpper(goodUuid), "", codes.OK},
		{
			"uuid without dashes",
			strings.ReplaceAll(goodUuid, "-", ""),
			"",
			codes.InvalidArgument,
		},
		{"uuid too short", goodUuid[:len(goodUuid)-1], "",
			codes.InvalidArgument},
		{"uuid too long", goodUuid + "0", "", codes.InvalidArgument},
		{
			"uuid with a non-hex digit",
			"3f2504e0-4f89-41d3-9a0c-0305e82c330g",
			"",
			codes.InvalidArgument,
		},
		{
			"uuid in braces",
			"{" + goodUuid + "}",
			"",
			codes.InvalidArgument,
		},
		{
			"uuid with the dashes misplaced",
			"3f2504e04-f89-41d3-9a0c-0305e82c3301",
			"",
			codes.InvalidArgument,
		},
		{"nguid 31 hex", "", goodNguid[:31], codes.InvalidArgument},
		{"nguid 33 hex", "", goodNguid + "0", codes.InvalidArgument},
		{
			"nguid with a non-hex digit",
			"",
			"0123456789abcdef0123456789abcdeg",
			codes.InvalidArgument,
		},
		{
			"nguid in the dashed uuid form",
			"",
			goodUuid,
			codes.InvalidArgument,
		},
		{
			"a good uuid does not excuse a bad nguid",
			goodUuid,
			"xyz",
			codes.InvalidArgument,
		},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateDevIdentity",
				validateDevIdentity(item.uuid, item.nguid), item.want)
		})
	}
}

// ---------------------------------------------------------------------------
// Clone source geometry (architecture.md, Clones)
// ---------------------------------------------------------------------------

// TestValidateCloneGeometry pins the source-geometry bounds of a
// CreateClone request (architecture.md, Clones): src_slice_cnt in [1,
// MaxSliceCntPerSp], src_stripe_unit a power of two from MinStripeUnit to
// MaxStripeUnit whose product with src_slice_cnt is at most the widest
// stripe row, and src_cluster_size a power of two from MinStoreClusterSize
// to MaxStoreClusterSize: a pool's own bounds, by name, so a pool this
// cluster accepts is a legal clone source. Every case states all three
// numbers, the other two always legal.
func TestValidateCloneGeometry(t *testing.T) {
	const kib = uint64(1024)
	unit, cluster := uint64(common.MinStripeUnit),
		uint64(common.MinStoreClusterSize)
	cases := []struct {
		name     string
		sliceCnt uint32
		unit     uint64
		cluster  uint64
		want     codes.Code
	}{
		{"the smallest legal geometry", 1, unit, cluster, codes.OK},
		{"the widest row", common.MaxSliceCntPerSp,
			common.MaxNvmeTcpCmdBytes / common.MaxSliceCntPerSp,
			common.MaxStoreClusterSize, codes.OK},
		{"src_slice_cnt 0", 0, unit, cluster, codes.InvalidArgument},
		{"src_slice_cnt above MaxSliceCntPerSp", common.MaxSliceCntPerSp + 1,
			unit, cluster, codes.InvalidArgument},
		{"src_stripe_unit 0", 1, 0, cluster, codes.InvalidArgument},
		{"src_stripe_unit 12 KiB, not a power of two", 1, 12 * kib, cluster,
			codes.InvalidArgument},
		{"src_stripe_unit over its maximum", 1, 2 * common.MaxStripeUnit,
			cluster, codes.InvalidArgument},
		{"a row over the widest", common.MaxSliceCntPerSp,
			common.MaxStripeUnit, cluster, codes.InvalidArgument},
		{"src_cluster_size 0", 1, unit, 0, codes.InvalidArgument},
		{"src_cluster_size below its minimum", 1, unit,
			common.MinStoreClusterSize / 2, codes.InvalidArgument},
		{"src_cluster_size over its maximum", 1, unit,
			2 * common.MaxStoreClusterSize, codes.InvalidArgument},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateCloneGeometry",
				validateCloneGeometry(item.sliceCnt, item.unit,
					item.cluster), item.want)
		})
	}
}

// ---------------------------------------------------------------------------
// Bitmaps (architecture.md, Clones)
// ---------------------------------------------------------------------------

// TestValidateBitmap pins the one thing validateBitmap asserts about a
// bitmap. GW14 makes the payload opaque — AppendCloneBitmap stores the bytes
// verbatim and never inspects a bit — so the payload rule is that an append
// must actually carry something (architecture.md, Clones).
func TestValidateBitmap(t *testing.T) {
	cases := []struct {
		name   string
		bitmap []byte
		want   codes.Code
	}{
		{"nil", nil, codes.InvalidArgument},
		{"empty", []byte{}, codes.InvalidArgument},
		{"one zero byte is still a bitmap", []byte{0}, codes.OK},
		{"arbitrary bytes", []byte{0xff, 0x00, 0x7f}, codes.OK},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			validateWantCode(t, "validateBitmap",
				validateBitmap(item.bitmap), item.want)
		})
	}
}

// ---------------------------------------------------------------------------
// GrowSlice (architecture.md, GrowSlice)
// ---------------------------------------------------------------------------

// TestValidateGrowExtCnt pins GrowSlice's rule on ext_cnt (architecture.md,
// GrowSlice): a zero ext_cnt is refused rather than defaulted. A grow adds
// one data group, which the request's ext_cnt only asks for: the group's size
// is computed (model.GrowExtCnt).
func TestValidateGrowExtCnt(t *testing.T) {
	validateWantCode(t, "validateGrowExtCnt", validateGrowExtCnt(4),
		codes.OK)
	validateWantCode(t, "validateGrowExtCnt", validateGrowExtCnt(0),
		codes.InvalidArgument)
}
