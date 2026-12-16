//go:build neptone_system

// Command report turns `go test -json` output of the system suite into a
// JUnit XML file (one testcase per scenario) and a markdown summary.
// Scenarios that only reproduced known backend defects are reported as
// "known-failure" (JUnit: skipped with the defect notes), scenarios that
// skipped with E2E-NOT-IMPLEMENTED as "not-implemented".
package main

import (
	"bufio"
	"encoding/json"
	"encoding/xml"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type event struct {
	Time    time.Time `json:"Time"`
	Action  string    `json:"Action"`
	Test    string    `json:"Test"`
	Elapsed float64   `json:"Elapsed"`
	Output  string    `json:"Output"`
}

type scen struct {
	ID, Name, Title string
	Status          string // pass, fail, skip, known-failure, not-implemented, not-run
	Elapsed         float64
	Output          strings.Builder
	Known           []string
	NotImpl         string
	Failures        []string
}

var nameRE = regexp.MustCompile(`^TestSystem/(parallel|serial)/(S(\d\d))_([a-z0-9_-]+)(/.*)?$`)

func main() {
	in := flag.String("in", "", "go test -json output")
	junit := flag.String("junit", "", "JUnit XML output")
	md := flag.String("md", "", "markdown summary output")
	cards := flag.String("scenarios", "", "scenario cards directory")
	elapsed := flag.Int("elapsed", 0, "wall-clock seconds of the run")
	flag.Parse()
	f, e := os.Open(*in)
	if e != nil {
		fail(e)
	}
	defer f.Close()
	byID := map[string]*scen{}
	var order []string
	var other strings.Builder
	topFailed := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var ev event
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			other.WriteString(sc.Text() + "\n")
			continue
		}
		m := nameRE.FindStringSubmatch(ev.Test)
		if m == nil {
			if ev.Action == "output" && (ev.Test == "" || ev.Test == "TestSystem") {
				other.WriteString(ev.Output)
			}
			if ev.Action == "fail" && (ev.Test == "TestSystem" || ev.Test == "") {
				topFailed = true
			}
			continue
		}
		id := m[2]
		s := byID[id]
		if s == nil {
			s = &scen{ID: id, Name: m[4], Status: "running"}
			byID[id] = s
			order = append(order, id)
		}
		switch ev.Action {
		case "output":
			s.Output.WriteString(ev.Output)
			if i := strings.Index(ev.Output, "E2E-KNOWN-FAILURE "); i >= 0 {
				s.Known = append(s.Known, strings.TrimSpace(ev.Output[i+len("E2E-KNOWN-FAILURE "):]))
			}
			if i := strings.Index(ev.Output, "E2E-NOT-IMPLEMENTED "); i >= 0 {
				s.NotImpl = strings.TrimSpace(ev.Output[i+len("E2E-NOT-IMPLEMENTED "):])
			}
		case "pass", "fail", "skip":
			if m[5] == "" {
				s.Status, s.Elapsed = ev.Action, ev.Elapsed
			} else if ev.Action == "fail" {
				s.Failures = append(s.Failures, strings.TrimPrefix(m[5], "/"))
			}
		}
	}
	titles := map[string]string{}
	if *cards != "" {
		paths, _ := filepath.Glob(filepath.Join(*cards, "*.md"))
		for _, p := range paths {
			base := filepath.Base(p)
			if len(base) < 3 || base[2] != '-' {
				continue
			}
			id := "S" + base[:2]
			b, _ := os.ReadFile(p)
			title := strings.TrimSuffix(base[3:], ".md")
			for _, l := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(l, "# ") {
					title = strings.TrimLeft(strings.TrimSpace(l[2:]), "0123456789 ")
					break
				}
			}
			titles[id] = title
			if byID[id] == nil {
				byID[id] = &scen{ID: id, Name: strings.TrimSuffix(base[3:], ".md"), Status: "not-run"}
				order = append(order, id)
			}
		}
	}
	sort.Strings(order)
	counts := map[string]int{}
	for _, id := range order {
		s := byID[id]
		s.Title = titles[id]
		switch {
		case s.Status == "pass" && len(s.Known) > 0:
			s.Status = "known-failure"
		case s.Status == "skip" && s.NotImpl != "":
			s.Status = "not-implemented"
		case s.Status == "running":
			s.Status = "fail" // interrupted (timeout or panic)
		}
		counts[s.Status]++
	}
	if *junit != "" {
		writeJUnit(*junit, order, byID)
	}
	if *md != "" {
		var b strings.Builder
		fmt.Fprintf(&b, "# NeptoneD system tests\n\n")
		fmt.Fprintf(&b, "Run: %s, wall clock %dm%02ds. ", time.Now().UTC().Format(time.RFC3339), *elapsed/60, *elapsed%60)
		keys := []string{"pass", "known-failure", "fail", "not-implemented", "skip", "not-run"}
		var parts []string
		for _, k := range keys {
			if counts[k] > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", counts[k], k))
			}
		}
		fmt.Fprintf(&b, "%s.\n\n| Scenario | Result | Time | Notes |\n|---|---|---|---|\n", strings.Join(parts, ", "))
		for _, id := range order {
			s := byID[id]
			notes := strings.Join(s.Known, "; ")
			if s.NotImpl != "" {
				notes = s.NotImpl
			}
			if s.Status == "fail" {
				notes = "failed: " + strings.Join(s.Failures, ", ")
				if lines := failureLines(s.Output.String()); lines != "" {
					notes += " — " + lines
				}
			}
			notes = strings.ReplaceAll(strings.ReplaceAll(notes, "|", "\\|"), "\n", " ")
			if len(notes) > 600 {
				notes = notes[:600] + "…"
			}
			title := s.Title
			if title == "" {
				title = s.Name
			}
			fmt.Fprintf(&b, "| %s %s | %s | %.0fs | %s |\n", s.ID, title, s.Status, s.Elapsed, notes)
		}
		if topFailed && counts["fail"] == 0 {
			fmt.Fprintf(&b, "\nThe run failed outside the scenarios:\n\n```\n%s\n```\n", lastLines(other.String(), 30))
		}
		_ = os.WriteFile(*md, []byte(b.String()), 0o644)
	}
	if counts["fail"] > 0 || topFailed {
		os.Exit(1)
	}
}

func failureLines(out string) string {
	var keep []string
	for _, l := range strings.Split(out, "\n") {
		t := strings.TrimSpace(l)
		if strings.Contains(t, ".go:") && !strings.Contains(t, "E2E-KNOWN-FAILURE") && !strings.Contains(t, ": step: ") && !strings.Contains(t, "transcript: ") && !strings.HasPrefix(t, "---") {
			keep = append(keep, t)
		}
		if len(keep) >= 3 {
			break
		}
	}
	return strings.Join(keep, " / ")
}

func lastLines(s string, n int) string {
	l := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}

type jSuite struct {
	XMLName  xml.Name `xml:"testsuite"`
	Name     string   `xml:"name,attr"`
	Tests    int      `xml:"tests,attr"`
	Failures int      `xml:"failures,attr"`
	Skipped  int      `xml:"skipped,attr"`
	Time     string   `xml:"time,attr"`
	Cases    []jCase  `xml:"testcase"`
}
type jCase struct {
	Name      string    `xml:"name,attr"`
	Classname string    `xml:"classname,attr"`
	Time      string    `xml:"time,attr"`
	Failure   *jMessage `xml:"failure,omitempty"`
	Skipped   *jMessage `xml:"skipped,omitempty"`
	SystemOut string    `xml:"system-out,omitempty"`
}
type jMessage struct {
	Message string `xml:"message,attr"`
	Body    string `xml:",chardata"`
}

func writeJUnit(path string, order []string, by map[string]*scen) {
	s := jSuite{Name: "neptoned-system"}
	var total float64
	for _, id := range order {
		x := by[id]
		c := jCase{Name: x.ID + " " + x.Name, Classname: "e2e.system", Time: fmt.Sprintf("%.1f", x.Elapsed), SystemOut: x.Output.String()}
		total += x.Elapsed
		switch x.Status {
		case "fail":
			c.Failure = &jMessage{Message: "scenario failed", Body: lastLines(x.Output.String(), 60)}
			s.Failures++
		case "known-failure":
			c.Skipped = &jMessage{Message: "KNOWN FAILURE: " + strings.Join(x.Known, "; ")}
			s.Skipped++
		case "not-implemented", "skip", "not-run":
			c.Skipped = &jMessage{Message: x.Status + ": " + x.NotImpl}
			s.Skipped++
		}
		s.Cases = append(s.Cases, c)
	}
	s.Tests, s.Time = len(s.Cases), fmt.Sprintf("%.1f", total)
	b, _ := xml.MarshalIndent(s, "", "  ")
	_ = os.WriteFile(path, append([]byte(xml.Header), b...), 0o644)
}

func fail(e error) {
	fmt.Fprintln(os.Stderr, "report:", e)
	os.Exit(2)
}
