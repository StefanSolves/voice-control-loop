package core

import (
	"fmt"
	"sync"

	"voice-control-loop/internal/ports"
)

// Registry holds the tools the brain may call. It is the single lookup
// the gate uses to resolve a ToolCall to an executor and to read its
// read-only vs side-effecting policy. Custom tools are added with
// Register; the specs handed to the provider at connect time come from
// Specs, so a registered tool is automatically advertised.
//
// Safe for concurrent use.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]ports.Tool
	order []string
}

// NewRegistry returns a registry pre-populated with tools. It panics on
// a duplicate or unnamed tool, which is a wiring bug.
func NewRegistry(tools ...ports.Tool) *Registry {
	r := &Registry{tools: make(map[string]ports.Tool, len(tools))}
	for _, t := range tools {
		if err := r.Register(t); err != nil {
			panic(err)
		}
	}
	return r
}

// Register adds a tool. Names must be unique and non-empty.
func (r *Registry) Register(t ports.Tool) error {
	name := t.Spec().Name
	if name == "" {
		return fmt.Errorf("registry: tool %T has an empty name", t)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.tools[name]; dup {
		return fmt.Errorf("registry: tool %q already registered", name)
	}
	r.tools[name] = t
	r.order = append(r.order, name)
	return nil
}

// Lookup resolves a tool by name.
func (r *Registry) Lookup(name string) (ports.Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Specs returns every registered tool's spec in registration order.
func (r *Registry) Specs() []ports.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	specs := make([]ports.ToolSpec, 0, len(r.order))
	for _, name := range r.order {
		specs = append(specs, r.tools[name].Spec())
	}
	return specs
}
