package agent

import (
	"unicode/utf8"

	"github.com/distributed-nvme/distributed-nvme/common"
)

// TextCutMark is what a cut puts where it took text out: in front of the
// end CutText keeps, and between the head and the end CutAgentText keeps
// (common.TextCutMark).
const TextCutMark = common.TextCutMark

// CutText is text cut to max bytes by its start, so the cause at its end
// stays: a cut text begins with TextCutMark, and a cut never splits a UTF-8
// sequence. A text within max bytes is returned as it is.
func CutText(text string, max int) string {
	if len(text) <= max {
		return text
	}
	keep := text[len(text)-(max-len(TextCutMark)):]
	for len(keep) > 0 && !utf8.RuneStart(keep[0]) {
		keep = keep[1:]
	}
	return TextCutMark + keep
}

// CutAgentText cuts text to common.AgentTextMax bytes, the row text cap of
// architecture.md, Live-state reporting (common.CutRowText): a longer text
// keeps its head, what failed and the object it names, and its end, where a
// command's cause is, with TextCutMark between, so what a cut takes out is
// the middle, a command line or its long output. Every
// text an agent writes into a row or beside one goes through it, so the
// agent's memory, its replies and the inspect replies carry one cut text,
// and two writers of one text cut it alike. The agent's log record of a
// command (log.md, OS commands and file IO) keeps a command's text whole.
func CutAgentText(text string) string {
	return common.CutRowText(text)
}

// CutIoStatError is a counter read's error text cut to
// common.IoStatErrorMax bytes by its start (CutText), so the cause at its
// end stays: the text a BdevIoStat's read_error carries.
func CutIoStatError(text string) string {
	return CutText(text, common.IoStatErrorMax)
}
