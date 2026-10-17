package tools

import (
	"testing"

	"voice-control-loop/internal/core"
)

func TestStatusToolRequiresConfirmation(t *testing.T) {
	if !(StatusTool{}).RequiresConfirmation() {
		t.Fatal("setStatus must stay gated by the human-in-the-loop confirm gate")
	}
}

func TestStatusToolDeclarationBasics(t *testing.T) {
	d := StatusTool{}.Declaration()
	if d.Name != "setStatus" {
		t.Errorf("want name=setStatus, got %q", d.Name)
	}
	if d.Parameters == nil {
		t.Fatal("parameters must be set")
	}
	if _, ok := d.Parameters.Properties["state"]; !ok {
		t.Error("state parameter missing from declaration")
	}
}

func TestStatusToolRunWritesToStoreWithOperatorSource(t *testing.T) {
	store := core.NewStatusStore("healthy")
	tool := StatusTool{Store: store}

	result, err := tool.Run(map[string]any{"state": "standby"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, _ := result["state"].(string); got != "standby" {
		t.Errorf("returned state: want standby, got %q", got)
	}

	snap := store.Get()
	if snap.State != "standby" {
		t.Errorf("store state: want standby, got %q", snap.State)
	}
	if snap.Source != "operator" {
		t.Errorf("store source: want operator, got %q", snap.Source)
	}
}

func TestStatusToolRunNotifiesSubscribers(t *testing.T) {
	store := core.NewStatusStore("healthy")

	var seen []core.StatusSnapshot
	store.Subscribe(func(s core.StatusSnapshot) { seen = append(seen, s) })

	tool := StatusTool{Store: store}
	if _, err := tool.Run(map[string]any{"state": "live"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(seen) != 1 {
		t.Fatalf("want 1 subscriber callback, got %d", len(seen))
	}
	if seen[0].State != "live" || seen[0].Source != "operator" {
		t.Errorf("subscriber received wrong snapshot: %+v", seen[0])
	}
}

func TestStatusToolRunWithNilStoreStillSucceeds(t *testing.T) {
	// Defensive: if a caller forgets to wire the store, Run must not
	// panic. The dashboard just won't reflect the change.
	tool := StatusTool{}
	result, err := tool.Run(map[string]any{"state": "incident"})
	if err != nil {
		t.Fatalf("Run should not error without a store: %v", err)
	}
	if got, _ := result["status"].(string); got != "ok" {
		t.Errorf("want status=ok, got %q", got)
	}
}

func TestOperatorSetThroughStatusToolSurfacesInStatsReader(t *testing.T) {
	// End-to-end: an operator setStatus must flow through the store so
	// a reader (stats.StateFn is wired to store.Get().State in main)
	// sees the operator value, until a new monitor event overrides.
	store := core.NewStatusStore("healthy")

	// Fake stats-side reader: it only looks at the state string.
	read := func() string { return store.Get().State }

	if read() != "healthy" {
		t.Fatalf("initial reader state: want healthy, got %q", read())
	}

	// Monitor fires an anomaly: state goes degraded.
	store.Set("degraded", "monitor", "test anomaly")
	if read() != "degraded" {
		t.Fatalf("after monitor anomaly: want degraded, got %q", read())
	}

	// Operator confirms setStatus("standby"); reader must now report standby.
	if _, err := (StatusTool{Store: store}).Run(map[string]any{"state": "standby"}); err != nil {
		t.Fatal(err)
	}
	if read() != "standby" {
		t.Fatalf("after operator setStatus: want standby, got %q", read())
	}

	// Next monitor event overrides the operator value.
	store.Set("self-healed", "monitor", "quiet window")
	if read() != "self-healed" {
		t.Fatalf("next monitor event should override operator: got %q", read())
	}
}
