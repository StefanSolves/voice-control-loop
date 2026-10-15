package agent

import (
	"regexp"
	"strings"
)

// Decision is the outcome of matching a user utterance against the
// confirmation rule for a pending tool call.
type Decision int

const (
	DecisionUnclear Decision = iota
	DecisionConfirm
	DecisionReject
)

func (d Decision) String() string {
	switch d {
	case DecisionConfirm:
		return "confirm"
	case DecisionReject:
		return "reject"
	default:
		return "unclear"
	}
}

var (
	nameRe = regexp.MustCompile(`\batlas\b`)

	puncRe = regexp.MustCompile(`[.,!?;:]+`)

	// affirmRes is deliberately tight. Words that commonly PRECEDE a
	// new instruction ("okay now fix it", "sure, now...", "yup, and
	// also...") are excluded so a mid-sentence filler never fires an
	// action.
	affirmRes = []*regexp.Regexp{
		regexp.MustCompile(`\byes\b`),
		regexp.MustCompile(`\byeah\b`),
		regexp.MustCompile(`\byep\b`),
		regexp.MustCompile(`\bdo it\b`),
		regexp.MustCompile(`\bgo ahead\b`),
		regexp.MustCompile(`\bproceed\b`),
		regexp.MustCompile(`\bconfirm\b`),
		regexp.MustCompile(`\bconfirmed\b`),
		regexp.MustCompile(`\bcorrect\b`),
		regexp.MustCompile(`\baffirmative\b`),
	}

	rejectRes = []*regexp.Regexp{
		regexp.MustCompile(`\bno\b`),
		regexp.MustCompile(`\bnope\b`),
		regexp.MustCompile(`\bdon'?t\b`),
		regexp.MustCompile(`\bstop\b`),
		regexp.MustCompile(`\bcancel\b`),
		regexp.MustCompile(`\bwait\b`),
		regexp.MustCompile(`\bhold on\b`),
		regexp.MustCompile(`\bnegative\b`),
		regexp.MustCompile(`\bincorrect\b`),
		regexp.MustCompile(`\bunsure\b`),
		// Balances the broadened affirmatives: "not sure", "not yet",
		// "that's not right", etc. must NOT fall through to the
		// permissive "sure" / "correct" matchers.
		regexp.MustCompile(`\bnot\s+(?:sure|yet|right|correct|now|really|quite|certain)\b`),
	}
)

// NameMentioned reports whether the utterance addresses Atlas by name.
// Matched as a whole-word, case-insensitive "atlas". The gate uses
// this to decide whether to open the wake-then-converse window;
// MatchConfirmation itself is name-agnostic.
func NameMentioned(utterance string) bool {
	s := strings.ToLower(strings.TrimSpace(utterance))
	if s == "" {
		return false
	}
	s = puncRe.ReplaceAllString(s, " ")
	return nameRe.MatchString(s)
}

// MatchConfirmation classifies a user utterance as a confirmation,
// rejection, or neither, based ONLY on the affirmative / negative
// phrases it contains. Addressing the assistant by name is NOT
// required at this layer; the gate decides engagement via NameMentioned
// and the wake window before calling into the matcher.
//
// Rejections are scanned before affirmations so that a mixed utterance
// like "yes but no, don't" resolves to the safer outcome.
func MatchConfirmation(utterance string) Decision {
	s := strings.ToLower(strings.TrimSpace(utterance))
	if s == "" {
		return DecisionUnclear
	}
	s = puncRe.ReplaceAllString(s, " ")

	for _, p := range rejectRes {
		if p.MatchString(s) {
			return DecisionReject
		}
	}
	for _, p := range affirmRes {
		if p.MatchString(s) {
			return DecisionConfirm
		}
	}
	return DecisionUnclear
}
