package audiotranscode

import (
	"fmt"
	"slices"
	"testing"
)

func sched(maxRunning int) *Service {
	return &Service{S: Settings{MaxRunningPerAccount: maxRunning}, jobs: map[string]*Job{}, queued: map[Priority]map[string][]*Job{}, rr: map[Priority][]string{}, runBy: map[string]int{}}
}

func (s *Service) add(account string, prio Priority, n int) {
	for i := range n {
		j := &Job{Key: fmt.Sprintf("%s%d-%d", account, prio, i), Account: account, Priority: prio, State: "queued"}
		s.jobs[j.Key] = j
		s.enqueueLocked(j)
	}
}

func (s *Service) drain(running bool) []string {
	var out []string
	for j := s.nextLocked(); j != nil; j = s.nextLocked() {
		out = append(out, j.Key)
		if running {
			s.runBy[j.Account]++
		}
	}
	return out
}

func TestSchedulerPriorityAndRoundRobin(t *testing.T) {
	s := sched(1)
	s.add("a", PriorityDownload, 3) // one album download
	s.add("b", PriorityDownload, 1)
	s.add("c", PriorityFill, 1) // a listener's stream completion
	got := s.drain(false)
	want := []string{"c2-0", "a1-0", "b1-0", "a1-1", "a1-2"}
	if !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}

func TestSchedulerPerAccountRunningCap(t *testing.T) {
	s := sched(1)
	s.add("a", PriorityDownload, 4)
	s.runBy["a"] = 1 // a already has a running job
	s.add("b", PriorityDownload, 2)
	j := s.nextLocked()
	if j.Account != "b" {
		t.Fatalf("account at its running cap was picked over b: %s", j.Key)
	}
	s.runBy["b"] = 1
	// Everyone at the cap: work conserving, take the next in order.
	if j = s.nextLocked(); j == nil {
		t.Fatal("idle worker with queued work")
	}
}

func TestSchedulerDequeueAndPromote(t *testing.T) {
	s := sched(2)
	s.add("a", PriorityDownload, 2)
	j := s.jobs["a1-0"]
	s.dequeueLocked(j)
	j.Priority = PriorityFill
	s.enqueueLocked(j)
	if got := s.drain(false); !slices.Equal(got, []string{"a1-0", "a1-1"}) {
		t.Fatalf("promotion order %v", got)
	}
	s.add("x", PriorityDownload, 1)
	s.removeLocked(s.jobs["x1-0"])
	if got := s.drain(false); len(got) != 0 || len(s.rr[PriorityDownload]) != 0 {
		t.Fatalf("removed job still queued: %v %v", got, s.rr)
	}
}
