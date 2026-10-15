package agent

import "testing"

func TestMatchConfirmationIsNameAgnostic(t *testing.T) {
	// MatchConfirmation only looks at affirm/reject words. The gate
	// handles engagement (name required, or wake window open) BEFORE
	// calling into the matcher.
	cases := []struct {
		name     string
		input    string
		expected Decision
	}{
		{"empty", "", DecisionUnclear},

		// Bare affirmatives / rejections — accepted at the matcher
		// layer. In production the gate would have gated on name /
		// wake window before this point.
		{"bare yes", "yes", DecisionConfirm},
		{"bare do it", "do it", DecisionConfirm},
		{"bare no", "no", DecisionReject},
		{"bare cancel", "cancel", DecisionReject},

		// Name-prefixed classics still work.
		{"yes with name", "yes, Atlas", DecisionConfirm},
		{"name leading do it", "Atlas, do it", DecisionConfirm},
		{"go ahead with name", "go ahead, Atlas", DecisionConfirm},
		{"name plus confirmed", "Atlas, confirmed", DecisionConfirm},
		{"name plus affirmative", "Atlas, affirmative", DecisionConfirm},
		{"case insensitive confirm", "DO IT", DecisionConfirm},

		// Current compact affirmative vocabulary.
		{"confirm (bare verb)", "confirm", DecisionConfirm},
		{"affirm correct", "correct", DecisionConfirm},
		{"thats correct", "that's correct", DecisionConfirm},
		{"name plus proceed", "Atlas, proceed", DecisionConfirm},

		// Removed-from-matcher cases: words that commonly precede a
		// new instruction MUST NOT trigger a confirmation.
		{"okay now fix it (filler)", "okay now fix it", DecisionUnclear},
		{"okay alone (removed)", "okay", DecisionUnclear},
		{"ok alone (removed)", "ok", DecisionUnclear},
		{"sure (removed)", "sure", DecisionUnclear},
		{"im sure (removed)", "I'm sure", DecisionUnclear},
		{"yup (removed)", "yup", DecisionUnclear},
		{"go for it (removed)", "go for it", DecisionUnclear},
		{"please do (removed)", "please do", DecisionUnclear},
		{"snapshot it (removed; use 'do it')", "Atlas, snapshot it", DecisionUnclear},
		{"capture it (removed)", "Atlas, capture it", DecisionUnclear},
		{"conforme (removed)", "conforme", DecisionUnclear},
		{"confirming (removed; keep confirm/confirmed)", "confirming", DecisionUnclear},

		// Reject patterns.
		{"name plus dont", "Atlas, don't", DecisionReject},
		{"name plus stop", "Atlas, stop", DecisionReject},
		{"hold on with name", "hold on, Atlas", DecisionReject},
		{"name plus negative", "Atlas, negative", DecisionReject},
		{"incorrect bare", "incorrect", DecisionReject},
		{"thats incorrect", "that's incorrect", DecisionReject},
		{"unsure bare", "unsure", DecisionReject},

		// New negations that pair with the broadened affirmatives;
		// each MUST win over its matching affirm word (rejects scan first).
		{"not sure (counters sure)", "not sure", DecisionReject},
		{"im not sure", "I'm not sure", DecisionReject},
		{"not yet (defer counts as reject)", "not yet", DecisionReject},
		{"not now", "not now", DecisionReject},
		{"not quite", "not quite", DecisionReject},
		{"not right", "not right", DecisionReject},
		{"not correct (counters correct)", "not correct", DecisionReject},
		{"thats not correct", "that's not correct", DecisionReject},
		{"not really", "not really", DecisionReject},
		{"not certain", "not certain", DecisionReject},

		// Rejection beats affirmation on mixed utterances (safer).
		{"mixed resolves to reject", "yes but no, don't", DecisionReject},
		{"name mixed resolves to reject", "Atlas, yes but no, don't", DecisionReject},
		{"sure but not yet", "sure, but not yet", DecisionReject},

		// Word boundary edges — the broadened matchers MUST NOT fire
		// on partial-word matches.
		{"yesterday is not yes", "atlas yesterday", DecisionUnclear},
		{"atlasrocks is not atlas, but go ahead still matches", "atlasrocks go ahead", DecisionConfirm},
		{"ensure does not match sure", "please ensure the service is up", DecisionUnclear},
		{"surely does not match sure", "surely you jest", DecisionUnclear},
		{"treasure does not match sure", "find the treasure", DecisionUnclear},
		{"correctly does not match correct", "it's running correctly", DecisionUnclear},
		{"correction does not match correct", "small correction needed", DecisionUnclear},
		{"conforms does not match conforme", "it conforms to spec", DecisionUnclear},

		// Pure chit-chat with name but no verb → still Unclear.
		{"name only", "Atlas", DecisionUnclear},
		{"name plus question", "Atlas, what time is it", DecisionUnclear},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MatchConfirmation(tc.input)
			if got != tc.expected {
				t.Errorf("MatchConfirmation(%q) = %s; want %s", tc.input, got, tc.expected)
			}
		})
	}
}

func TestNameMentioned(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		wantHit bool
	}{
		{"empty", "", false},
		{"bare atlas", "atlas", true},
		{"capitalised Atlas", "Atlas", true},
		{"shouting ATLAS", "ATLAS", true},
		{"hey atlas", "hey atlas", true},
		{"please atlas go ahead", "please, Atlas, go ahead", true},
		{"name in middle", "ok Atlas confirm", true},

		{"no name just yes", "yes", false},
		{"no name just do it", "do it", false},
		{"word boundary atlasrocks", "atlasrocks go ahead", false},
		{"word boundary ratlas", "ratlas", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NameMentioned(tc.input)
			if got != tc.wantHit {
				t.Errorf("NameMentioned(%q) = %v; want %v", tc.input, got, tc.wantHit)
			}
		})
	}
}
