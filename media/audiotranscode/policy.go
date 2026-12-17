package audiotranscode

import (
	"slices"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// Policy restricts an existing encoder ladder. Original is always implicit.
type Policy struct {
	SourceMiB int64    `json:"source_mib"`
	FileMiB   int64    `json:"file_mib"`
	Rules     []Rule   `json:"rules"`
	Mode      string   `json:"mode"`
	Profiles  []string `json:"profiles"`
	MaxMiB    int64    `json:"max_mib"`
	IdleDays  int      `json:"idle_days"`
}

// Rule picks one output for a source codec, subject to the no-upscale check.
type Rule struct {
	Source  string `json:"source"`
	Encoder string `json:"encoder"`
	Profile string `json:"profile"`
}

func (v Policy) accepts(size int64) bool {
	return (v.FileMiB == 0 || size <= v.FileMiB<<20) && (v.MaxMiB == 0 || size <= v.MaxMiB<<20)
}

func (v Policy) plan(src SourceInfo, c Class, enc, lossless *Encoder, cap int64) []Representation {
	profiles := v.Profiles
	matched := false
	codec := apiCodec(src.Codec)
	for _, rule := range v.Rules {
		if rule.Source == codec {
			row, _ := LookupEncoder(rule.Encoder)
			enc = &row
			matched = true
			profiles = []string{rule.Profile}
			break
		}
	}
	plan := Plan(src, c, enc, lossless)
	plan = slices.DeleteFunc(plan, func(r Representation) bool {
		return r.Profile != Original && (!slices.Contains(profiles, r.Profile) || !r.Passthrough && (!v.accepts(r.EstimatedBytes) || r.EstimatedBytes > cap))
	})
	if matched && len(plan) == 2 {
		plan[1].ruleTarget = true
	}
	return plan
}

type Policies struct {
	SharedMiB int64  `json:"shared_mib"`
	Music     Policy `json:"music"`
	Audiobook Policy `json:"audiobook"`
	Podcast   Policy `json:"podcast"`
}

func Defaults() Policies {
	makePolicy := func(c Class, days int) Policy {
		return Policy{Rules: []Rule{}, Mode: "on_demand", Profiles: Profiles(c)[1:], IdleDays: days}
	}
	return Policies{Music: makePolicy(Music, 30), Audiobook: makePolicy(Spoken, 30), Podcast: makePolicy(Spoken, 7)}
}

func (p Policies) For(kind string) Policy {
	switch kind {
	case audiocore.KindMusic:
		return p.Music
	case audiocore.KindAudiobook:
		return p.Audiobook
	case audiocore.KindPodcast:
		return p.Podcast
	}
	return Policy{}
}

var ruleSources = map[string][]string{
	audiocore.KindMusic:     {"mp3", "aac", "flac", "alac", "opus", "vorbis", "pcm"},
	audiocore.KindAudiobook: {"mp3", "aac"},
	audiocore.KindPodcast:   {"mp3", "aac", "flac"},
}

func (p Policies) Valid(ceiling int64) bool {
	if p.SharedMiB < 0 || p.SharedMiB > ceiling>>20 {
		return false
	}
	for _, k := range []string{audiocore.KindMusic, audiocore.KindAudiobook, audiocore.KindPodcast} {
		v := p.For(k)
		if v.Mode != "on_demand" && v.Mode != "original" && v.Mode != "cached" || v.IdleDays < 0 || v.IdleDays > 3650 || v.MaxMiB < 0 || v.MaxMiB > ceiling>>20 || len(v.Profiles) == 0 {
			return false
		}
		if v.FileMiB < 0 || v.FileMiB > ceiling>>20 || v.SourceMiB < 0 || v.SourceMiB > 1<<20 || v.Rules == nil {
			return false
		}
		seen := map[string]bool{}
		for _, r := range v.Rules {
			if seen[r.Source] || !slices.Contains(ruleSources[k], r.Source) {
				return false
			}
			if r.Encoder != "aac" && r.Encoder != "opus-mp4" {
				return false
			}
			if !slices.Contains(v.Profiles, r.Profile) || kbps(r.Profile) == 0 || r.Encoder == "aac" && kbps(r.Profile) < 32 {
				return false
			}
			seen[r.Source] = true
		}
		c, _ := ClassOf(k)
		for i, name := range v.Profiles {
			if !slices.Contains(ladders[c][1:], name) || slices.Contains(v.Profiles[:i], name) {
				return false
			}
		}
	}
	return true
}

// Policies returns an immutable snapshot. A zero limit inherits the parent cap.
func (c *Cache) Policies() Policies {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.policies
}

func (c *Cache) Configure(p Policies, ceiling int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.policies = p
	c.max = ceiling
	if p.SharedMiB > 0 {
		c.max = min(ceiling, p.SharedMiB<<20)
	}
	c.sweepLocked("")
}

// Clear removes idle entries of one kind. "all" also includes legacy sidecars.
func (c *Cache) Clear(kind string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	before := len(c.entries)
	c.sweepLocked(kind)
	return before - len(c.entries)
}

func (c *Cache) sweepLocked(clear string) {
	now := c.now()
	for _, e := range c.entries {
		if e.inUse != 0 || e.pins != 0 {
			continue
		}
		policy := c.policies.For(e.Kind)
		days := policy.IdleDays
		expired := days > 0 && now.Sub(e.lastUsed) >= time.Duration(days)*24*time.Hour
		selected := clear == "all" || clear != "" && clear == e.Kind
		if selected || clear == "" && (expired || !policy.accepts(e.Size)) {
			c.dropLocked(e)
			c.Evictions++
		}
	}
	if clear != "" {
		return
	}
	for _, k := range []string{audiocore.KindMusic, audiocore.KindAudiobook, audiocore.KindPodcast} {
		c.fitKindLocked(k, 0)
	}
	c.evictLocked(0)
}

func (c *Cache) fitKindLocked(kind string, need int64) bool {
	policy := c.policies.For(kind)
	if !policy.accepts(need) {
		return false
	}
	limit := policy.MaxMiB << 20
	if limit == 0 {
		return true
	}

	return c.trimLocked(kind, c.usage[kind]+need-limit)
}

func (c *Cache) Usage() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]int64{"music": c.usage["music"], "audiobook": c.usage["audiobook"], "podcast": c.usage["podcast"], "legacy": c.usage[""]}
}

func (c *Cache) Sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked("")
}

func (c *Cache) Limit() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.max
}
