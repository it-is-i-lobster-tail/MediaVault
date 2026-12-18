package scan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStore keeps scans, the report and the recorded files in memory.
type fakeStore struct {
	mu      sync.Mutex
	now     int64
	lib     Library
	scans   map[string]*Scan
	entries map[string][]Entry
	known   map[string][]Known // folder id -> rows
	n       int
}

func newFakeStore(lib Library) *fakeStore {
	return &fakeStore{now: 1_000_000, lib: lib, scans: map[string]*Scan{}, entries: map[string][]Entry{}, known: map[string][]Known{}}
}

func (s *fakeStore) id(prefix string) string { s.n++; return fmt.Sprintf("%s%d", prefix, s.n) }

func (s *fakeStore) CreateScanWith(_ context.Context, libraryID, trigger string) (Scan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := &Scan{ID: s.id("scan"), LibraryID: libraryID, State: Queued, Trigger: trigger, CreatedAt: s.now}
	s.scans[sc.ID] = sc
	return *sc, nil
}

func (s *fakeStore) MarkScanRunning(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now
	s.scans[id].State, s.scans[id].StartedAt = Running, &now
	return nil
}

func (s *fakeStore) GetScan(_ context.Context, id string) (Scan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sc, ok := s.scans[id]
	if !ok {
		return Scan{}, errors.New("no such scan")
	}
	return *sc, nil
}

func (s *fakeStore) MarkScanFinished(_ context.Context, id, state string, c Counters, msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scans[id].State, s.scans[id].Counters, s.scans[id].Error = state, c, msg
	return nil
}

func (s *fakeStore) AddScanEntries(_ context.Context, id string, e []Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[id] = append(s.entries[id], e...)
	return nil
}

func (s *fakeStore) ScanLibrary(context.Context, string) (Library, error) { return s.lib, nil }

func (s *fakeStore) KnownFiles(_ context.Context, folderID string) ([]Known, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.known[folderID]), nil
}

// rels lists a folder's recorded files as "rel" or "rel (missing)".
func (s *fakeStore) rels(folderID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, k := range s.known[folderID] {
		if k.MissingSince != nil {
			out = append(out, k.RelPath+" (missing)")
		} else {
			out = append(out, k.RelPath)
		}
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// fakeSource is a folder held in memory: rel -> size.
type fakeSource struct {
	files      map[string]int64
	err        error             // Tree fails with it: the folder is unavailable
	incomplete map[string]string // what Tree could not read completely
}

func (f *fakeSource) Tree(_ context.Context, names Names, _ Reporter) (*Dir, WalkStats, error) {
	if f.err != nil {
		return nil, WalkStats{}, f.err
	}
	root := &Dir{}
	stats := WalkStats{Incomplete: maps.Clone(f.incomplete)}
	for _, rel := range slices.Sorted(maps.Keys(f.files)) {
		name := rel[strings.LastIndexByte(rel, '/')+1:]
		c := names.Class(name)
		if c == ClassMedia {
			stats.Media++
		}
		root.Files = append(root.Files, &File{Name: name, Rel: rel, Size: f.files[rel], Mtime: 1, Key: "k:" + rel, Class: c})
	}
	return root, stats, nil
}

func (f *fakeSource) Read(string, int64) ([]byte, error)      { return nil, errors.New("no sidecars") }
func (f *fakeSource) WorkerInput(rel string) (string, string) { return "fake", rel }
func (f *fakeSource) Open(string) (fs.File, error)            { return nil, errors.New("not here") }
func (f *fakeSource) Close() error                            { return nil }

// fakeClassifier makes one item per original and records files the way a
// kind's store would.
type fakeClassifier struct {
	testNames
	st *fakeStore
}

func (c *fakeClassifier) Begin(j *Job) Plan { return &fakePlan{st: c.st} }

type fakePlan struct {
	st        *fakeStore
	originals []*Original
}

func (p *fakePlan) Classify(folders []*Listing) []*Original {
	for _, f := range folders {
		if !f.OK {
			continue
		}
		for _, file := range f.Tree.Of(ClassMedia) {
			p.originals = append(p.originals, &Original{File: file, FolderID: f.ID})
		}
	}
	return p.originals
}

func (p *fakePlan) Apply(context.Context) error {
	s := p.st
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range p.originals {
		rows := s.known[o.FolderID]
		if o.Known == nil {
			s.known[o.FolderID] = append(rows, Known{ID: s.id("file"), RelPath: o.File.Rel, FileKey: o.File.Key, Size: o.File.Size, Mtime: o.File.Mtime})
			continue
		}
		for i := range rows {
			if rows[i].ID == o.Known.ID {
				rows[i].RelPath, rows[i].MissingSince = o.File.Rel, nil
			}
		}
	}
	return nil
}

func (p *fakePlan) Finish(_ context.Context, missing, gone []string) error {
	s := p.st
	s.mu.Lock()
	defer s.mu.Unlock()
	for f, rows := range s.known {
		var keep []Known
		for _, k := range rows {
			if slices.Contains(gone, k.ID) {
				continue
			}
			if slices.Contains(missing, k.ID) {
				now := s.now
				k.MissingSince = &now
			}
			keep = append(keep, k)
		}
		s.known[f] = keep
	}
	return nil
}

func (p *fakePlan) Process(context.Context) error { return nil }

// env is a library of fake folders scanned by the framework.
type env struct {
	t       *testing.T
	st      *fakeStore
	svc     *Service
	sources map[string]*fakeSource
}

func newEnv(t *testing.T, grace time.Duration, folders ...string) *env {
	lib := Library{ID: "lib", Kind: "fake", Mode: ModeVault}
	e := &env{t: t, sources: map[string]*fakeSource{}}
	for _, id := range folders {
		lib.Folders = append(lib.Folders, Folder{ID: id, Root: "r", Path: id})
		e.sources[id] = &fakeSource{files: map[string]int64{}}
	}
	e.st = newFakeStore(lib)
	svc, err := New(Deps{Store: e.st, Classifiers: map[string]Classifier{"fake": &fakeClassifier{st: e.st}}, MissingGrace: grace})
	if err != nil {
		t.Fatal(err)
	}
	svc.open = func(f Folder) Source { return e.sources[f.ID] }
	e.svc = svc
	t.Cleanup(func() { svc.Close(context.Background()) })
	return e
}

func (e *env) put(folder string, rels ...string) {
	for _, r := range rels {
		e.sources[folder].files[r] = 100
	}
}

func (e *env) rm(folder string, rels ...string) {
	for _, r := range rels {
		delete(e.sources[folder].files, r)
	}
}

// scan runs one scan to its end and returns it with its report codes.
func (e *env) scan(opts StartOptions) (Scan, []string) {
	e.t.Helper()
	ctx := context.Background()
	sc, err := e.svc.StartWith(ctx, "lib", opts)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.svc.Wait(ctx, sc.ID); err != nil {
		e.t.Fatal(err)
	}
	e.st.mu.Lock()
	defer e.st.mu.Unlock()
	e.st.now += 1000
	var codes []string
	for _, x := range e.st.entries[sc.ID] {
		codes = append(codes, x.Code)
	}
	return *e.st.scans[sc.ID], codes
}

func (e *env) want(folder, rels string) {
	e.t.Helper()
	if got := e.st.rels(folder); got != rels {
		e.t.Fatalf("recorded files of %s: %q, want %q", folder, got, rels)
	}
}

var manual = StartOptions{}

// TestNothingVanishesAtOnce: a file that is gone is marked missing by the
// scan that misses it and deleted only by a later scan that still cannot
// find it; a file that comes back is no longer missing.
func TestNothingVanishesAtOnce(t *testing.T) {
	e := newEnv(t, 0, "f")
	e.put("f", "a.mkv", "b.mkv", "c.mkv")
	if sc, _ := e.scan(manual); sc.State != Done || sc.FilesSeen != 3 {
		t.Fatalf("first scan %s, seen %d", sc.State, sc.FilesSeen)
	}
	e.want("f", "a.mkv,b.mkv,c.mkv")
	e.rm("f", "b.mkv", "c.mkv")
	e.scan(manual)
	e.want("f", "a.mkv,b.mkv (missing),c.mkv (missing)")
	e.put("f", "c.mkv")
	e.scan(manual)
	e.want("f", "a.mkv,c.mkv")
}

// TestRenameFollowedByFileKey: a file found at a new path with the same
// identity is the recorded file, moved, not a new one plus a missing one.
func TestRenameFollowedByFileKey(t *testing.T) {
	e := newEnv(t, 0, "f")
	e.put("f", "a.mkv")
	e.scan(manual)
	id := e.st.known["f"][0].ID
	e.rm("f", "a.mkv")
	e.sources["f"].files["b.mkv"] = 100
	e.st.known["f"][0].FileKey = "k:b.mkv" // the same file under its new name
	e.scan(manual)
	e.want("f", "b.mkv")
	if e.st.known["f"][0].ID != id {
		t.Errorf("the renamed file got a new id")
	}
}

// TestUnavailableFolderKeepsFiles: a folder that cannot be listed, or that
// held files and now holds no original at all, changes nothing, forced or
// not for the first and unless forced for the second.
func TestUnavailableFolderKeepsFiles(t *testing.T) {
	e := newEnv(t, 0, "f", "g")
	e.put("f", "a.mkv", "b.mkv")
	e.put("g", "x.mkv")
	e.scan(manual)

	e.sources["f"].err = errors.New("media root \"r\" is not configured")
	for range 2 {
		sc, codes := e.scan(StartOptions{Force: true})
		if sc.State != Done || !strings.Contains(sc.Error, "unavailable") || !slices.Contains(codes, CodeFolderUnavailable) {
			t.Fatalf("scan %s %q %v", sc.State, sc.Error, codes)
		}
	}
	e.want("f", "a.mkv,b.mkv")
	e.want("g", "x.mkv")

	e.sources["f"].err = nil
	e.rm("f", "a.mkv", "b.mkv")
	for range 2 {
		if _, codes := e.scan(manual); !slices.Contains(codes, CodeFolderUnavailable) {
			t.Fatalf("emptied folder not reported: %v", codes)
		}
	}
	e.want("f", "a.mkv,b.mkv")
	e.scan(StartOptions{Force: true})
	e.want("f", "a.mkv (missing),b.mkv (missing)")
}

// TestMassMissingNeedsForce: when 90% or more of 20 or more files vanish at
// once they are marked missing but never deleted, until a forced scan.
func TestMassMissingNeedsForce(t *testing.T) {
	e := newEnv(t, 0, "f")
	var all []string
	for i := range massMissingMin {
		all = append(all, fmt.Sprintf("v%02d.mkv", i))
	}
	e.put("f", all...)
	e.scan(manual)
	e.rm("f", all[2:]...)
	for range 2 {
		if _, codes := e.scan(manual); !slices.Contains(codes, CodeMassMissing) {
			t.Fatalf("mass_missing not reported: %v", codes)
		}
	}
	if n := len(e.st.known["f"]); n != massMissingMin {
		t.Fatalf("%d files recorded after mass vanishing, want all %d", n, massMissingMin)
	}
	e.scan(StartOptions{Force: true})
	e.want("f", "v00.mkv,v01.mkv")
}

// TestMissingGrace: a watch or scheduled scan deletes a missing file only
// once it has been missing for the grace; a manual scan does at once.
func TestMissingGrace(t *testing.T) {
	for _, trig := range []string{TriggerWatch, TriggerSchedule} {
		t.Run(trig, func(t *testing.T) {
			e := newEnv(t, time.Hour, "f")
			e.put("f", "a.mkv", "b.mkv")
			e.scan(StartOptions{Trigger: trig})
			e.rm("f", "b.mkv")
			e.scan(StartOptions{Trigger: trig})
			if _, codes := e.scan(StartOptions{Trigger: trig}); !slices.Contains(codes, CodeMissingGrace) {
				t.Fatalf("missing_grace not reported: %v", codes)
			}
			e.want("f", "a.mkv,b.mkv (missing)")
			e.st.now += time.Hour.Milliseconds()
			e.scan(StartOptions{Trigger: trig})
			e.want("f", "a.mkv")
		})
	}
	e := newEnv(t, time.Hour, "f")
	e.put("f", "a.mkv", "b.mkv")
	e.scan(manual)
	e.rm("f", "b.mkv")
	e.scan(StartOptions{Trigger: TriggerWatch})
	e.scan(manual)
	e.want("f", "a.mkv")
}

// TestIncompleteFolderNeverMissing: a file below a directory the Source
// could not read completely is never marked missing.
func TestIncompleteFolderNeverMissing(t *testing.T) {
	e := newEnv(t, 0, "f")
	e.put("f", "a.mkv", "d/b.mkv")
	e.scan(manual)
	e.rm("f", "d/b.mkv")
	e.sources["f"].incomplete = map[string]string{"d": CodeDirUnreadable}
	e.scan(manual)
	e.scan(manual)
	e.want("f", "a.mkv,d/b.mkv")
}

// TestModeStepOncePerOriginal: the library's mode step sees every
// classified original once, with the library and the original's Source,
// after the diff; an unbuilt mode fails the scan.
func TestModeStepOncePerOriginal(t *testing.T) {
	type call struct{ mode, folder, rel, known string }
	var calls []call
	var srcs []Source
	record := func(_ context.Context, lib Library, o *Original, src Source) (Stored, error) {
		k := ""
		if o.Known != nil {
			k = o.Known.ID
		}
		calls = append(calls, call{lib.Mode, o.FolderID, o.File.Rel, k})
		srcs = append(srcs, src)
		return Stored{}, nil
	}
	e := newEnv(t, 0, "f", "g")
	e.svc.steps = map[string]ModeStep{ModeVault: record, ModeNative: nativeStep}
	e.put("f", "a.mkv", "b.mkv", "notes.nfo")
	e.put("g", "c.mkv")
	e.scan(manual)
	want := []call{{ModeVault, "f", "a.mkv", ""}, {ModeVault, "f", "b.mkv", ""}, {ModeVault, "g", "c.mkv", ""}}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls %v, want %v", calls, want)
	}
	if srcs[0] != e.sources["f"] || srcs[2] != e.sources["g"] {
		t.Errorf("the step was not given the original's Source")
	}
	calls = nil
	e.scan(manual)
	if len(calls) != 3 || calls[0].known == "" {
		t.Errorf("second scan calls %v: want three, after the diff", calls)
	}

	e.st.lib.Mode = ModeNative
	calls = nil
	if sc, _ := e.scan(manual); sc.State != Failed || !strings.Contains(sc.Error, errNativeNotBuilt.Error()) {
		t.Errorf("native scan %s %q, want failed", sc.State, sc.Error)
	}
	if len(calls) != 0 {
		t.Errorf("vault step called for a native library")
	}

	e.st.lib.Mode = "other"
	if sc, _ := e.scan(manual); sc.State != Failed || !strings.Contains(sc.Error, "unknown library storage mode") {
		t.Errorf("scan of an unknown mode %s %q, want failed", sc.State, sc.Error)
	}
	if len(calls) != 0 {
		t.Errorf("a step was called for an unknown mode")
	}
}
