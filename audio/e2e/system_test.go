//go:build neptone_system

// Package e2e is the black-box system test suite. Each scenario has a card
// in e2e/scenarios/NN-name.md (purpose, steps, expected results) and a test
// function registered here. TestSystem runs the independent scenarios in
// parallel against one stack, then the disruptive ones (restarts, kills,
// restores, rotations, saturation, soak) one at a time, then the
// observability scenario last because it reads the whole run's logs.
//
// Run through e2e/stack.sh (make e2e, make e2e-run SCENARIO=08).
package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

type phase int

const (
	parallel phase = iota // independent: runs concurrently with the others
	serial                // disruptive: runs alone, after the parallel phase
	last                  // observability: after everything else
)

type scenario struct {
	num   int
	name  string
	phase phase
	fn    func(h *harness.H)
}

var scenarios []scenario

func register(num int, name string, p phase, fn func(h *harness.H)) {
	scenarios = append(scenarios, scenario{num, name, p, fn})
}

func (s scenario) id() string { return fmt.Sprintf("S%02d", s.num) }

func TestMain(m *testing.M) {
	code := m.Run()
	if s, e := harness.Shared(); e == nil {
		f, err := os.Create(filepath.Join(s.Env.Artifacts, "contract-coverage.txt"))
		if err == nil {
			s.Contract.Coverage(f)
			f.Close()
		}
		var b strings.Builder
		for _, k := range s.Known() {
			fmt.Fprintf(&b, "%s\t%s\treproduced=%v\t%s\t%s\n", k.Scenario, k.ID, k.Reproduced, k.Note, k.Observed)
		}
		_ = os.WriteFile(filepath.Join(s.Env.Artifacts, "known-failures.tsv"), []byte(b.String()), 0o644)
	}
	os.Exit(code)
}

func TestSystem(t *testing.T) {
	if _, e := harness.Shared(); e != nil {
		t.Fatalf("system-test stack: %v", e)
	}
	sort.Slice(scenarios, func(i, j int) bool { return scenarios[i].num < scenarios[j].num })
	run := func(t *testing.T, s scenario, par bool) {
		t.Run(s.id()+"_"+s.name, func(t *testing.T) {
			if par {
				t.Parallel()
			}
			s.fn(harness.New(t, s.id()))
		})
	}
	t.Run("parallel", func(t *testing.T) {
		for _, s := range scenarios {
			if s.phase == parallel {
				s := s
				t.Run(s.id()+"_"+s.name, func(t *testing.T) {
					t.Parallel()
					s.fn(harness.New(t, s.id()))
				})
			}
		}
	})
	t.Run("serial", func(t *testing.T) {
		for _, s := range scenarios {
			if s.phase == serial {
				run(t, s, false)
			}
		}
		for _, s := range scenarios {
			if s.phase == last {
				run(t, s, false)
			}
		}
	})
}
