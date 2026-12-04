// Copyright The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package testing

import (
	"testing"

	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/scheduler-library/pkg/preemption"
)

// VictimIdentityFilter is a preemption.PreemptionFilter that asserts every victim
// passed to PreemptVictim and UnpreemptVictim is one of the exact caller-provided
// instances of type T in allowed (pointer/value identity), and that state
// transitions are valid (never preempting an already-active victim or
// unpreempting a non-active victim).
type VictimIdentityFilter[T comparable] struct {
	t          *testing.T
	allowed    sets.Set[T]
	minVictims int

	// Active tracks the victims currently marked as preempted.
	Active sets.Set[T]

	// Preempted records every victim instance passed to PreemptVictim.
	Preempted sets.Set[T]

	// Unpreempted records every victim instance passed to UnpreemptVictim.
	Unpreempted sets.Set[T]
}

var _ preemption.PreemptionFilter = (*VictimIdentityFilter[*struct{}])(nil)

// NewVictimIdentityFilter returns a VictimIdentityFilter accepting only instances
// from allowed, initialized with initialActive victims marked preempted.
func NewVictimIdentityFilter[T comparable](t *testing.T, allowed, initialActive []T, minVictims int) *VictimIdentityFilter[T] {
	return &VictimIdentityFilter[T]{
		t:           t,
		allowed:     sets.New(allowed...),
		minVictims:  minVictims,
		Active:      sets.New(initialActive...),
		Preempted:   sets.New[T](),
		Unpreempted: sets.New[T](),
	}
}

// assertKnownInstance verifies that v has concrete type T and is present in allowed.
func (f *VictimIdentityFilter[T]) assertKnownInstance(method string, v preemption.PreemptionVictim) (T, bool) {
	f.t.Helper()
	tv, ok := v.(T)
	if !ok {
		var zero T
		f.t.Errorf("%s received %T, want %T", method, v, zero)
		return zero, false
	}
	if !f.allowed.Has(tv) {
		var zero T
		f.t.Errorf("%s received unknown %T instance %v", method, tv, tv)
		return zero, false
	}
	return tv, true
}

// PreemptVictim verifies v's identity, asserts it is not already active, and marks it active.
func (f *VictimIdentityFilter[T]) PreemptVictim(v preemption.PreemptionVictim) {
	f.t.Helper()
	if tv, ok := f.assertKnownInstance("PreemptVictim", v); ok {
		if f.Active.Has(tv) {
			f.t.Errorf("PreemptVictim called on already-active %T instance %v", tv, tv)
		}
		f.Active.Insert(tv)
		f.Preempted.Insert(tv)
	}
}

// UnpreemptVictim verifies v's identity, asserts it is currently active, and removes it from active.
func (f *VictimIdentityFilter[T]) UnpreemptVictim(v preemption.PreemptionVictim) {
	f.t.Helper()
	if tv, ok := f.assertKnownInstance("UnpreemptVictim", v); ok {
		if !f.Active.Has(tv) {
			f.t.Errorf("UnpreemptVictim called on non-active %T instance %v", tv, tv)
		}
		f.Active.Delete(tv)
		f.Unpreempted.Insert(tv)
	}
}

// MayFit reports whether at least minVictims are currently marked preempted.
func (f *VictimIdentityFilter[T]) MayFit() bool {
	return f.Active.Len() >= f.minVictims
}
