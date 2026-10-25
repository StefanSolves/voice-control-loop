package main

import (
	"testing"

	"voice-control-loop/internal/adapters/gemini"
)

func TestBuildProvider(t *testing.T) {
	cases := []struct {
		name, provider, tts string
		wantName            string
		wantComposed        bool
		wantErr             bool
	}{
		{name: "default is live", provider: "", wantName: "gemini"},
		{name: "live", provider: "live", wantName: "gemini"},
		{name: "composed with say", provider: "composed", tts: "say", wantName: "composed", wantComposed: true},
		{name: "composed with piper", provider: "composed", tts: "piper", wantName: "composed", wantComposed: true},
		{name: "unknown provider", provider: "claude", wantErr: true},
		{name: "unknown tts", provider: "composed", tts: "espeak", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, comp, err := buildProvider(tc.provider, gemini.ClientOptions{}, composedFlags{tts: tc.tts})
			if tc.wantErr {
				if err == nil {
					t.Fatal("want an error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.Name() != tc.wantName {
				t.Errorf("Name() = %q, want %q", p.Name(), tc.wantName)
			}
			if (comp != nil) != tc.wantComposed {
				t.Errorf("composed handle = %v, want present=%v", comp, tc.wantComposed)
			}
		})
	}
}
